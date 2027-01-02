// Adapted from sybxxx/codex-auto-retry scripts/source/{scanner,events}.go,
// commit 867da682d1863c4d4eb142aab3078aca4df8e0f3. MIT, see LICENSE.
// Copyright (c) 2026 sybxxx (TQY Local Tools)
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The optional second UUID identifies the initial turn, not the thread.
const rolloutUUID = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

var rolloutName = regexp.MustCompile(`(?i)(` + rolloutUUID + `)(?:_` + rolloutUUID + `)?\.jsonl$`)

func threadIDFromPath(path string) string {
	match := rolloutName.FindStringSubmatch(filepath.Base(path))
	if len(match) != 2 {
		return ""
	}
	return strings.ToLower(match[1])
}

const taskStatusIncomplete = "INCOMPLETE"

// ErrorText and TaskStatus are interpreted locally. Never log the reply or its
// full session row.
type RolloutEvent struct {
	ThreadID, TurnID, Kind, ErrorText, TaskStatus string
	Time                                          time.Time
}

type rolloutRow struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		Type             string          `json:"type"`
		TurnID           string          `json:"turn_id"`
		RootTurnID       string          `json:"root_turn_id"`
		StartedAt        int64           `json:"started_at"`
		CompletedAt      int64           `json:"completed_at"`
		ThreadID         string          `json:"thread_id"`
		ThreadCamel      string          `json:"threadId"`
		Error            json.RawMessage `json:"error"`
		Status           json.RawMessage `json:"status"`
		LastAgentMessage string          `json:"last_agent_message"`
		Item             struct {
			Type string `json:"type"`
		} `json:"item"`
		Goal threadGoal `json:"goal"`
	} `json:"payload"`
}

func taskStatusFromMessage(message string) string {
	message = strings.TrimRight(message, "\r\n")
	line := message
	if index := strings.LastIndexAny(message, "\r\n"); index >= 0 {
		line = message[index+1:]
	}
	if line == "TASK_STATUS: "+taskStatusIncomplete {
		return taskStatusIncomplete
	}
	return ""
}

func rolloutError(raw json.RawMessage) string {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var msg string
	if json.Unmarshal(raw, &msg) == nil {
		return strings.TrimSpace(msg)
	}
	var failure struct {
		Message string          `json:"message"`
		Code    string          `json:"code"`
		RawInfo json.RawMessage `json:"codex_error_info"`
		Info    struct {
			Connection struct {
				Status json.Number `json:"http_status_code"`
			} `json:"http_connection_failed"`
		} `json:"-"`
	}
	// codex_error_info may also be a plain enum. Preserve message in both cases.
	_ = json.Unmarshal(raw, &failure)
	if len(failure.RawInfo) > 0 && !bytes.Equal(failure.RawInfo, []byte("null")) {
		_ = json.Unmarshal(failure.RawInfo, &failure.Info)
	}
	msg = strings.TrimSpace(failure.Message + " " + failure.Code)
	if code := failure.Info.Connection.Status.String(); code != "" {
		msg = strings.TrimSpace(msg + " HTTP " + code)
	}
	if msg == "" && len(failure.RawInfo) > 0 && !bytes.Equal(failure.RawInfo, []byte("null")) {
		var kind string
		if json.Unmarshal(failure.RawInfo, &kind) == nil {
			msg = strings.TrimSpace(kind)
		} else {
			var obj map[string]json.RawMessage
			if json.Unmarshal(failure.RawInfo, &obj) == nil {
				for k := range obj {
					msg = strings.TrimSpace(k)
					break
				}
			}
		}
	}
	return msg
}

// Only the first record is needed to verify ownership. Ignore text, runtime
// settings, tool output and credentials. A subagent's source is an object.
func rolloutIdentity(file *os.File, thread string, desktopOnly bool) bool {
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			ID         string `json:"id"`
			Originator string `json:"originator"`
			Source     string `json:"source"`
			Parent     string `json:"parent_thread_id"`
		} `json:"payload"`
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(file, 0, 4<<20), 32<<10)
	line, err := reader.ReadBytes('\n')
	if err != nil || json.Unmarshal(line, &meta) != nil || meta.Type != "session_meta" ||
		meta.Payload.ID != thread || meta.Payload.Parent != "" {
		return false
	}
	// Desktop 26.1209 uses the same "vscode" source string as the extension.
	// Live bridge ownership is checked by the caller, independently of originator.
	if meta.Payload.Source == "" || meta.Payload.Originator == "" {
		return false
	}
	return !desktopOnly || (strings.EqualFold(meta.Payload.Originator, "Codex Desktop") &&
		(meta.Payload.Source == "vscode" || meta.Payload.Source == "appServer" || meta.Payload.Source == "app_server"))
}

// Read only complete rows, never a partially flushed terminal event. A large
// compacted record may exceed the tail bound. Its small, authoritative
// item_completed event follows it and carries both the thread and turn IDs.
const rolloutTail = 2 << 20

func rolloutSlice(file *os.File, offset, size int64) ([]byte, int64, bool) {
	start := max(offset, size-rolloutTail)
	if start < 0 || size <= start {
		return nil, offset, false
	}
	buf := make([]byte, size-start)
	if _, err := file.ReadAt(buf, start); err != nil {
		return nil, offset, false
	}
	end := bytes.LastIndexByte(buf, '\n') + 1
	buf = buf[:end]
	if start > offset {
		_, buf, _ = bytes.Cut(buf, []byte{'\n'})
	}
	return buf, start + int64(end), int64(end) == size-start
}

// A failure is actionable only when it remains the latest terminal event.
// This is a veto, never a source of commands. The server's runtime status,
// turn ID and ownership are independently checked before each write.
func verifyRollout(path, threadID, turnID string, compacted bool, observed *turn, interruptedGoal *threadGoal) bool {
	return verifyRolloutStatus(path, threadID, turnID, compacted, "", observed, interruptedGoal)
}

func verifyRolloutTaskStatus(path, threadID, turnID, status string, observed *turn) bool {
	if status != taskStatusIncomplete {
		return false
	}
	return verifyRolloutStatus(path, threadID, turnID, false, status, observed, nil)
}

func verifyRolloutStatus(path, threadID, turnID string, compacted bool, requiredTaskStatus string, observed *turn, interruptedGoal *threadGoal) bool {
	if threadID == "" || turnID == "" || threadIDFromPath(path) != threadID ||
		!filepath.IsAbs(path) || strings.EqualFold(filepath.Base(filepath.Dir(path)), "archived_sessions") {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() || !rolloutIdentity(file, threadID, false) {
		return false
	}
	buf, _, whole := rolloutSlice(file, 0, before.Size())
	if !whole || !rolloutMatchesStatus(buf, before.Size() > rolloutTail, threadID, turnID,
		compacted, requiredTaskStatus, observed, interruptedGoal) {
		return false
	}
	after, err := os.Stat(path)
	return err == nil && os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

// Locate the newest turn without decoding earlier runs as current events.
// A fork can contain another thread's history. Long individual turns and
// compactions may push their own task_started beyond the bounded tail.
func rolloutMatches(buf []byte, truncated bool, threadID, turnID string, compacted bool, observed *turn, interruptedGoal *threadGoal) bool {
	return rolloutMatchesStatus(buf, truncated, threadID, turnID, compacted, "", observed, interruptedGoal)
}

func rolloutMatchesStatus(buf []byte, truncated bool, threadID, turnID string, compacted bool,
	requiredTaskStatus string, observed *turn, interruptedGoal *threadGoal) bool {
	found := false
	for end := len(buf); end > 0; {
		start := bytes.LastIndexByte(buf[:end-1], '\n') + 1
		line := buf[start:end]
		end = start
		if !bytes.Contains(line, []byte(`"task_started"`)) {
			continue
		}
		var row rolloutRow
		if json.Unmarshal(line, &row) == nil && row.Type == "event_msg" && row.Payload.Type == "task_started" {
			if row.Payload.TurnID != turnID {
				return false
			}
			buf, found = buf[start:], true
			break
		}
	}
	if !found && !truncated {
		return false
	}
	var proof, matched bool
	for len(buf) > 0 {
		var line []byte
		line, buf, _ = bytes.Cut(buf, []byte{'\n'})
		// Different event types may reuse "status", "thread_id", "item"
		// and "goal" with unrelated schemas. Decode only lifecycle records.
		var kind struct {
			Type    string `json:"type"`
			Payload struct {
				Type string `json:"type"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &kind) != nil {
			return false
		}
		if kind.Type != "event_msg" {
			if matched {
				return false
			}
			continue
		}
		switch kind.Payload.Type {
		case "task_started", "task_complete", "turn_aborted", "thread_rolled_back",
			"thread_goal_updated", "user_message", "item_completed":
		case "token_count", "thread_settings_applied", "raw_response_completed":
			if !matched {
				continue
			}
		default:
			if matched {
				return false
			}
			continue
		}
		var row rolloutRow
		if json.Unmarshal(line, &row) != nil {
			return false
		}
		p := row.Payload
		if (p.ThreadID != "" && p.ThreadID != threadID) || (p.ThreadCamel != "" && p.ThreadCamel != threadID) {
			if p.Type == "task_started" || p.Type == "task_complete" || matched {
				return false
			}
			continue
		}
		// Desktop can persist its automatic pause just after task_complete.
		// Allow only the single revision also seen live and confirmed by goal/get.
		if p.Type == "thread_goal_updated" && interruptedGoal != nil && p.Goal == *interruptedGoal &&
			p.Goal.ThreadID == threadID && (p.TurnID == "" || p.TurnID == turnID) {
			interruptedGoal = nil
			continue
		}
		// Unexpected activity after the candidate terminal event is a veto,
		// including a user request, abort, rollback or a new in-flight turn.
		if matched {
			if (p.Type == "token_count" || p.Type == "thread_settings_applied" ||
				p.Type == "raw_response_completed") && (p.TurnID == "" || p.TurnID == turnID) {
				continue
			}
			return false
		}
		switch p.Type {
		case "task_started":
			if p.TurnID != turnID {
				return false
			}
			if observed != nil && (p.RootTurnID != observed.RootTurnID || p.StartedAt != observed.StartedAt) {
				return false
			}
		case "turn_aborted", "thread_rolled_back":
			return false
		case "thread_goal_updated":
			if p.Goal.Status != "active" {
				return false
			}
		case "item_completed":
			if p.Item.Type == "ContextCompaction" && p.TurnID == turnID && p.ThreadID == threadID {
				proof = true
			} else if p.Item.Type == "UserMessage" && ((compacted && proof) || p.TurnID != turnID) {
				return false
			}
		case "user_message":
			// Automatic compaction can precede this turn's original input.
			// Only a dedicated Watchdog compaction must have no later input.
			if (compacted && proof) || (p.TurnID != "" && p.TurnID != turnID) {
				return false
			}
		case "task_complete":
			if p.TurnID != turnID {
				return false
			}
			// With a stale index the terminal record must independently match
			// the live notification, even if the start fell outside the tail.
			if observed != nil {
				if p.RootTurnID != observed.RootTurnID || p.StartedAt != observed.StartedAt || p.CompletedAt != observed.CompletedAt {
					return false
				}
				if requiredTaskStatus != "" {
					if observed.Error != nil || observed.Status != "completed" {
						return false
					}
				} else if !compacted {
					var saved struct{ Message string }
					if observed.Error == nil || json.Unmarshal(p.Error, &saved) != nil ||
						saved.Message == "" || saved.Message != observed.Error.Message {
						return false
					}
				}
			}
			if requiredTaskStatus != "" {
				matched = !compacted && (len(p.Error) == 0 || string(p.Error) == "null") &&
					(len(p.Status) == 0 || string(p.Status) == `"completed"`) &&
					taskStatusFromMessage(p.LastAgentMessage) == requiredTaskStatus
			} else if compacted {
				matched = proof && (len(p.Error) == 0 || string(p.Error) == "null") && (len(p.Status) == 0 || string(p.Status) == `"completed"`)
			} else {
				matched = rolloutError(p.Error) != "" && (len(p.Status) == 0 || string(p.Status) == `"failed"`)
			}
			if !matched {
				return false
			}
		}
	}
	return matched
}

type rolloutWatcher struct {
	started         time.Time
	offsets         map[string]int64
	allowNonDesktop bool
}

// Like the upstream scanner, baseline existing files at EOF and retain byte
// cursors. Only read growth under sessions, never archived_sessions. A newly
// copied old file must also pass a timestamp check to generate a notification.
func (w *rolloutWatcher) scan(ctx context.Context, home string, emit func(RolloutEvent)) {
	next := make(map[string]int64)
	_ = filepath.WalkDir(filepath.Join(home, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		thread := threadIDFromPath(path)
		if thread == "" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		key := strings.ToLower(filepath.Clean(path))
		offset := w.offsets[key]
		next[key] = info.Size()
		if w.offsets == nil || info.Size() <= offset {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			next[key] = offset
			return nil
		}
		defer file.Close()
		buf, end, whole := rolloutSlice(file, offset, info.Size())
		next[key] = end
		if !bytes.Contains(buf, []byte(`"task_complete"`)) {
			return nil
		}
		if !whole {
			// A partial row after a terminal event can still veto it. Revisit
			// the terminal event once the next row has been fully flushed.
			next[key] = offset
			return nil
		}
		var candidate RolloutEvent
		for len(buf) > 0 {
			var line []byte
			line, buf, _ = bytes.Cut(buf, []byte{'\n'})
			if !bytes.Contains(line, []byte(`"task_complete"`)) {
				continue
			}
			var row rolloutRow
			if json.Unmarshal(line, &row) != nil || row.Type != "event_msg" || row.Payload.Type != "task_complete" {
				continue
			}
			stamp, err := time.Parse(time.RFC3339Nano, row.Timestamp)
			if err != nil || stamp.Before(w.started) || stamp.After(time.Now().Add(time.Minute)) {
				continue
			}
			candidate = RolloutEvent{
				ThreadID: thread, TurnID: row.Payload.TurnID, Kind: row.Payload.Type,
				ErrorText: rolloutError(row.Payload.Error), Time: stamp,
				TaskStatus: taskStatusFromMessage(row.Payload.LastAgentMessage),
			}
		}
		if !rolloutIdentity(file, thread, !w.allowNonDesktop) {
			return nil
		}
		if candidate.TaskStatus == taskStatusIncomplete &&
			verifyRolloutTaskStatus(path, thread, candidate.TurnID, taskStatusIncomplete, nil) {
			emit(candidate)
		} else if candidate.ErrorText != "" &&
			verifyRollout(path, thread, candidate.TurnID, false, nil, nil) {
			emit(candidate)
		}
		return nil
	})
	w.offsets = next
}

func observeRollouts(ctx context.Context, home string, emit func(RolloutEvent)) {
	observeRolloutsWithInterval(ctx, home, true, 4*time.Second, emit)
}

func observeBridgeRollouts(ctx context.Context, home string, emit func(RolloutEvent)) {
	observeRolloutsWithInterval(ctx, home, false, time.Second, emit)
}

func observeRolloutsWithInterval(ctx context.Context, home string, desktopOnly bool, interval time.Duration, emit func(RolloutEvent)) {
	if home == "" {
		return
	}
	w := rolloutWatcher{started: time.Now(), allowNonDesktop: !desktopOnly}
	w.scan(ctx, home, emit)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.scan(ctx, home, emit)
		}
	}
}
