package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	rollID         = "01a2706b-199e-78a2-9818-a9c57d403ccc"
	rollTurn       = "01a2706b-1a0f-7f13-bef7-5d5e74b8dbb8"
	rollMeta       = `{"type":"session_meta","payload":{"id":"` + rollID + `","originator":"Codex Desktop","source":"vscode"}}` + "\n"
	rollStart      = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"` + rollTurn + `"}}` + "\n"
	rollFailed     = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"` + rollTurn + `","error":{"message":"Upstream request failed","codex_error_info":{"http_connection_failed":{"http_status_code":503}}}}}` + "\n"
	rollComplete   = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"` + rollTurn + `","last_agent_message":null}}` + "\n"
	rollIncomplete = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"` + rollTurn +
		`","status":"completed","last_agent_message":"The task still needs work.\nTASK_STATUS: INCOMPLETE"}}` + "\n"
	rollProof   = `{"type":"event_msg","payload":{"type":"item_completed","thread_id":"` + rollID + `","turn_id":"` + rollTurn + `","item":{"type":"ContextCompaction","id":"c"}}}` + "\n"
	rollAborted = `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"` + rollTurn + `"}}` + "\n"
	rollPaused  = `{"type":"event_msg","payload":{"type":"thread_goal_updated","goal":{"status":"paused"}}}` + "\n"
)

func writeRolloutTest(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestTaskStatusFromMessage(t *testing.T) {
	for _, tc := range []struct {
		name, message, want string
	}{
		{"final incomplete marker", "Work remains.\nTASK_STATUS: INCOMPLETE\n", taskStatusIncomplete},
		{"windows line endings", "Work remains.\r\nTASK_STATUS: INCOMPLETE\r\n", taskStatusIncomplete},
		{"complete marker", "TASK_STATUS: COMPLETE", ""},
		{"blocked marker", "TASK_STATUS: BLOCKED", ""},
		{"marker is not final", "TASK_STATUS: INCOMPLETE\nMore text", ""},
		{"marker in code block", "```\nTASK_STATUS: INCOMPLETE\n```", ""},
		{"embedded marker", "Quoted TASK_STATUS: INCOMPLETE", ""},
		{"wrong capitalization", "TASK_STATUS: incomplete", ""},
		{"extra spaces", "TASK_STATUS: INCOMPLETE ", ""},
		{"empty answer", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := taskStatusFromMessage(tc.message); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRolloutIncompleteVerification(t *testing.T) {
	for _, tc := range []struct {
		name, rows string
		want       bool
	}{
		{"explicit final marker", rollStart + rollIncomplete, true},
		{"complete without marker", rollStart + rollComplete, false},
		{"failed turn", rollStart + rollFailed, false},
		{"new turn after marker", rollStart + rollIncomplete + strings.ReplaceAll(rollStart, rollTurn, rollID), false},
		{"user message after marker", rollStart + rollIncomplete + `{"type":"event_msg","payload":{"type":"user_message"}}` + "\n", false},
		{"non-final marker", rollStart + strings.Replace(rollIncomplete, `INCOMPLETE"`, `INCOMPLETE\nMore work."`, 1), false},
		{"wrong marker", rollStart + strings.Replace(rollIncomplete, "INCOMPLETE", "BLOCKED", 1), false},
		{"wrong turn", rollStart + strings.ReplaceAll(rollIncomplete, rollTurn, rollID), false},
		{"unexpected terminal status", rollStart + strings.Replace(rollIncomplete, `"completed"`, `"failed"`, 1), false},
		{"terminal error", rollStart + strings.Replace(rollIncomplete, `"status":"completed"`, `"status":"completed","error":{"message":"HTTP 503"}`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rolloutMatchesStatus([]byte(tc.rows), false, rollID, rollTurn, false,
				taskStatusIncomplete, nil, nil); got != tc.want {
				t.Fatalf("rolloutMatchesStatus returned %t, want %t", got, tc.want)
			}
		})
	}
}

func TestRolloutVerification(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-"+rollID+"_"+rollTurn+".jsonl")
	oversize := `{"type":"compacted","payload":{"message":"` + strings.Repeat("0", 3<<20) + `"}}` + "\n"
	for _, tc := range []struct {
		name, rows      string
		compacted, want bool
	}{
		{"failure", rollStart + rollFailed, false, true},
		{"missing-start", rollFailed, false, false},
		{"prior-pause", rollPaused + rollAborted + rollStart + rollFailed, false, true},
		{"prior-fork", strings.Replace(rollProof, rollID, rollTurn, 1) + rollStart + rollFailed, false, true},
		{"prior-shape", `{"type":"event_msg","payload":{"type":"legacy","item":"x","goal":false}}` + "\n" + rollStart + rollFailed, false, true},
		{"unrelated-shape", rollStart + `{"type":"event_msg","payload":{"type":"telemetry","thread_id":"other","item":"x","status":{"code":"ok"}}}` + "\n" + rollFailed, false, true},
		{"foreign-item", rollStart + strings.Replace(rollProof, rollID, rollTurn, 1) + rollFailed, false, true},
		{"wrong-terminal-owner", rollStart + strings.Replace(rollFailed, `"error":`, `"thread_id":"other","error":`, 1), false, false},
		{"current-aborted-after-history", rollPaused + rollStart + rollAborted + rollFailed, false, false},
		{"large-failure", rollStart + oversize + rollFailed, false, true},
		{"failure-after-activity", rollStart + rollFailed + `{"type":"event_msg","payload":{"type":"thread_settings_applied"}}` + "\n", false, true},
		{"large-compaction", rollStart + oversize + rollProof + rollComplete, true, true},
		{"success", rollStart + rollComplete, false, false},
		{"missing-proof", rollStart + rollComplete, true, false},
		{"new-turn", rollStart + rollFailed + rollStart, false, false},
		{"user-input", rollStart + rollFailed + `{"type":"event_msg","payload":{"type":"user_message"}}` + "\n", false, false},
		{"aborted", rollStart + rollAborted + rollFailed, false, false},
		{"abort-after", rollStart + rollFailed + rollAborted, false, false},
		{"paused", rollStart + rollPaused + rollFailed, false, false},
		{"partial", rollStart + rollFailed + "{", false, false},
		{"malformed", rollStart + rollFailed + "?\n", false, false},
		{"wrong-thread-proof", rollStart + strings.Replace(rollProof, rollID, rollTurn, 1) + rollComplete, true, false},
		{"wrong-turn-proof", rollStart + strings.Replace(rollProof, rollTurn, rollID, 1) + rollComplete, true, false},
		{"compaction-failed", rollStart + rollProof + rollFailed, true, false},
		{"compaction-paused", rollStart + rollProof + rollComplete + rollPaused, true, false},
		{"wrong-turn", rollStart + strings.Replace(rollFailed, rollTurn, rollID, 1), false, false},
		{"wrong-status", rollStart + strings.Replace(rollFailed, `"error":`, `"status":"interrupted","error":`, 1), false, false},
		{"quoted-error", rollStart + `{"type":"response_item","payload":{"type":"message","content":"task_complete HTTP 503"}}` + "\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeRolloutTest(t, file, rollMeta+tc.rows)
			if got := verifyRollout(file, rollID, rollTurn, tc.compacted, nil, nil); got != tc.want {
				t.Fatalf("verifyRollout returned %t", got)
			}
		})
	}
	for _, meta := range []string{
		strings.Replace(rollMeta, rollID, rollTurn, 1),
		strings.Replace(rollMeta, `"vscode"`, `{"subagent":{}}`, 1),
		strings.Replace(rollMeta, `"vscode"`, `"vscode","parent_thread_id":"parent"`, 1),
	} {
		writeRolloutTest(t, file, meta+rollStart+rollFailed)
		if verifyRollout(file, rollID, rollTurn, false, nil, nil) {
			t.Fatal("accepted mismatched thread or subagent")
		}
	}
}

func TestRolloutAutomaticCompaction(t *testing.T) {
	userItem := `{"type":"event_msg","payload":{"type":"item_completed","thread_id":"` + rollID +
		`","turn_id":"` + rollTurn + `","item":{"type":"UserMessage","id":"u"}}}` + "\n"
	userEvent := `{"type":"event_msg","payload":{"type":"user_message","turn_id":"` + rollTurn + `"}}` + "\n"
	for _, tc := range []struct {
		name, rows      string
		compacted, want bool
	}{
		{"failure after automatic compaction", rollStart + rollProof + userItem + rollFailed, false, true},
		{"legacy user event after automatic compaction", rollStart + rollProof + userEvent + rollFailed, false, true},
		{"foreign user turn", rollStart + rollProof + strings.Replace(userItem, rollTurn, rollID, 1) + rollFailed, false, false},
		{"new turn after automatic compaction", rollStart + rollProof + userItem + rollFailed + rollStart, false, false},
		{"user after failure", rollStart + rollProof + userItem + rollFailed + userItem, false, false},
		{"watchdog compaction with user input", rollStart + rollProof + userItem + rollComplete, true, false},
		{"watchdog compaction with legacy user input", rollStart + rollProof + userEvent + rollComplete, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rolloutMatches([]byte(tc.rows), false, rollID, rollTurn, tc.compacted, nil, nil); got != tc.want {
				t.Fatalf("rolloutMatches returned %t, want %t", got, tc.want)
			}
		})
	}
	if !rolloutMatchesStatus([]byte(rollStart+rollProof+userItem+rollIncomplete), false,
		rollID, rollTurn, false, taskStatusIncomplete, nil, nil) {
		t.Fatal("automatic compaction suppressed a later final INCOMPLETE reply")
	}
}

func TestRolloutObserverIncomplete(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "2026", "12", "13")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, rollID+".jsonl")
	now := time.Now()
	w := rolloutWatcher{started: now.Add(-time.Second)}
	var events []RolloutEvent
	scan := func() { w.scan(context.Background(), root, func(e RolloutEvent) { events = append(events, e) }) }
	writeRolloutTest(t, path, rollMeta+rollStart)
	scan()
	row := strings.Replace(rollIncomplete, `{"type"`, `{"timestamp":"`+now.Format(time.RFC3339Nano)+`","type"`, 1)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(row); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	scan()
	scan()
	if len(events) != 1 || events[0].ThreadID != rollID || events[0].TurnID != rollTurn ||
		events[0].Kind != "task_complete" || events[0].TaskStatus != taskStatusIncomplete || events[0].ErrorText != "" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestRolloutAutomaticPause(t *testing.T) {
	goal := &threadGoal{ThreadID: rollID, Status: "paused", UpdatedAt: 101}
	pause := strings.Replace(rollPaused, `"status":"paused"`, `"threadId":"`+rollID+`","status":"paused","updatedAt":101`, 1)
	for _, tc := range []struct {
		name, rows string
		want       bool
	}{
		{"before end", pause + rollFailed, true},
		{"after end", rollFailed + pause, true},
		{"different revision", rollFailed + strings.Replace(pause, ":101", ":102", 1), false},
		{"different thread", rollFailed + strings.Replace(pause, rollID, rollTurn, 1), false},
		{"different turn", rollFailed + strings.Replace(pause, `"goal":`, `"turn_id":"other","goal":`, 1), false},
		{"second pause", rollFailed + pause + pause, false},
		{"interrupted", rollFailed + pause + rollAborted, false},
		{"new turn", rollFailed + pause + strings.ReplaceAll(rollStart, rollTurn, rollID), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []byte(rollStart + tc.rows)
			if got := rolloutMatches(rows, false, rollID, rollTurn, false, nil, goal); got != tc.want {
				t.Fatalf("rolloutMatches returned %t", got)
			}
			if rolloutMatches(rows, false, rollID, rollTurn, false, nil, nil) {
				t.Fatal("accepted pause without automatic transition evidence")
			}
		})
	}
}

func TestRolloutObserver(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "2026", "12", "13")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, rollID+".jsonl")
	now := time.Now()
	stamped := func(t time.Time) string {
		return strings.Replace(rollFailed, `{"type"`, `{"timestamp":"`+t.Format(time.RFC3339Nano)+`","type"`, 1)
	}
	w := rolloutWatcher{started: now.Add(-time.Second)}
	var events []RolloutEvent
	scan := func() { w.scan(context.Background(), root, func(e RolloutEvent) { events = append(events, e) }) }
	data := rollMeta + rollStart + strings.Replace(stamped(now), rollTurn, rollID, 1)
	writeRolloutTest(t, path, data)
	scan()
	data += rollStart + stamped(now)
	writeRolloutTest(t, path, strings.TrimSuffix(data, "\n"))
	scan()
	if len(events) != 0 {
		t.Fatal("observed history or partial row")
	}
	writeRolloutTest(t, path, data)
	scan()
	scan()
	if len(events) != 1 || events[0].Kind != "task_complete" || events[0].ThreadID != rollID ||
		events[0].TurnID != rollTurn || events[0].ErrorText != "Upstream request failed HTTP 503" {
		t.Fatalf("unexpected event count or fields: %d", len(events))
	}
	for _, test := range []string{
		rollMeta + rollStart + stamped(now.Add(-time.Hour)),
		strings.Replace(rollMeta, "Codex Desktop", "VSCode", 1) + rollStart + stamped(now),
		rollMeta + rollStart + stamped(now) + rollAborted,
		rollMeta + rollStart + stamped(now) + rollStart,
		rollMeta + rollStart + rollComplete,
	} {
		writeRolloutTest(t, path, "")
		scan()
		writeRolloutTest(t, path, test)
		scan()
		if len(events) != 1 {
			t.Fatal("observed old, non-Desktop or superseded failure")
		}
	}
}

func TestRolloutObserverPartialRowAfterFailure(t *testing.T) {
	for _, tc := range []struct {
		name, following string
		want            int
	}{
		{"trailing-token-count", `{"type":"event_msg","payload":{"type":"token_count"}}` + "\n", 1},
		{"trailing-abort", rollAborted, 0},
		{"trailing-new-turn", rollStart, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "sessions")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, rollID+".jsonl")
			now := time.Now()
			w := rolloutWatcher{started: now.Add(-time.Second)}
			count := 0
			scan := func() { w.scan(context.Background(), root, func(RolloutEvent) { count++ }) }
			writeRolloutTest(t, path, rollMeta+rollStart)
			scan()
			rows := rollMeta + rollStart + strings.Replace(rollFailed, `{"type"`, `{"timestamp":"`+now.Format(time.RFC3339Nano)+`","type"`, 1)
			writeRolloutTest(t, path, rows+tc.following[:len(tc.following)/2])
			scan()
			scan()
			if count != 0 {
				t.Fatal("notified before the pending row was complete")
			}
			writeRolloutTest(t, path, rows+tc.following)
			scan()
			scan()
			if count != tc.want {
				t.Fatalf("got %d notifications, want %d", count, tc.want)
			}
		})
	}
}

func TestRolloutErrorEnum(t *testing.T) {
	if rolloutError(json.RawMessage(`{"message":"Maximum of 100 turns exceeded","codex_error_info":"other"}`)) != "Maximum of 100 turns exceeded" {
		t.Fatal("dropped error.message for enum-valued codex_error_info")
	}
	if rolloutError(json.RawMessage(`{"message":"","codex_error_info":"contextWindowExceeded"}`)) != "contextWindowExceeded" {
		t.Fatal("failed to fall back to enum-valued codex_error_info when message is empty")
	}
}
