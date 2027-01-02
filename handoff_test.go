package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestHandoffProjectResolution(t *testing.T) {
	for _, tc := range []struct {
		name, existing, want string
		ambiguous            bool
	}{
		{"explicit", "pinned", "pinned", false},
		{"paged", "", "exact", false},
		{"absent", "", "", false},
		{"shared root", "", "", true},
		{"failed lookup", "", "", true},
		{"stuck cursor", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := threadInfo{ID: rollID, Cwd: `D:\Repo\Main`, ProjectID: tc.existing, Model: "m", ModelProvider: "p"}
			n := 0
			rpc := func(_ context.Context, method string, params, dst any) error {
				n++
				if method != "project/list" || n > 2 || (n == 2 && params.(map[string]any)["cursor"] != "next") {
					t.Fatal("wrong pagination")
				}
				if tc.name == "failed lookup" {
					return errors.New("not available")
				}
				last := `{"data":[{"id":"exact","roots":[{"path":"D:\\other"},{"path":"d:\\REPO\\main\\"}]}]}`
				first := `{"data":[{"id":"parent","roots":[{"path":"D:\\Repo"}]},{"id":"prefix","roots":[{"path":"D:\\Repo\\Main2"}]}],"nextCursor":"next"}`
				if tc.name == "shared root" {
					first = `{"data":[{"id":"duplicate","roots":[{"path":"D:\\Repo\\Main"}]}],"nextCursor":"next"}`
				}
				if tc.name == "absent" {
					last = `{"data":[]}`
				}
				if n == 1 || tc.name == "stuck cursor" {
					return json.Unmarshal([]byte(first), dst)
				}
				return json.Unmarshal([]byte(last), dst)
			}
			src.resolveProject(context.Background(), rpc)
			if src.ProjectID != tc.want || (src.projectProblem != "") != tc.ambiguous || (tc.existing != "" && n != 0) {
				t.Fatalf("unexpected assignment %q, problem %q, calls %d", src.ProjectID, src.projectProblem, n)
			}
			if tc.ambiguous {
				b, _, _ := wireBridge(t)
				cur := &task{id: rollID, phase: checking, mode: newThread, epoch: "live"}
				b.e.tasks[rollID] = cur
				b.e.checked(cur, checkResult{source: &src})
				if b.e.tasks[rollID] != nil {
					t.Fatal("ambiguous assignment was not cancelled")
				}
			}
		})
	}
}

func TestProjectChangeDuringRecovery(t *testing.T) {
	b, client, _ := wireBridge(t)
	cur := &task{id: rollID, phase: checking, mode: newThread, epoch: "live"}
	b.e.tasks[rollID] = cur
	client(`{"id":12,"method":"thread/metadata/update","params":{"threadId":"` + rollID + `","gitInfo":{"sha":"test"}}}`)
	if b.e.tasks[rollID] != cur {
		t.Fatal("unrelated git metadata cancelled the recovery")
	}
	client(`{"id":13,"method":"thread/metadata/update","params":{"threadId":"` + rollID + `","projectId":"new"}}`)
	if b.e.tasks[rollID] != nil {
		t.Fatal("old project still owns the recovery")
	}
}

const unsupported = "本站不支持上下文压缩，请直接新开一个会话继续（此前已完成的轮次会自动保留计入通过率）"

func TestUnsupportedNeverRetriesOldThread(t *testing.T) {
	checkDirectHandoff(t, unsupported, "上游不支持压缩")
}

func TestContext250KHandoff(t *testing.T) {
	checkDirectHandoff(t, context250K, "会话上下文已达到或接近 250K 上限")
}

func checkDirectHandoff(t *testing.T, message, reason string) {
	t.Helper()
	for _, mode := range []action{nothing, compact, retry, resumeIncomplete, handoffTurn} {
		t.Run("after-"+string(mode), func(t *testing.T) {
			b, _, _ := wireBridge(t)
			e := &b.e
			e.limitMode = func() action { return compact }
			e.retryDelay = retryBackoff.delay
			cur := &task{id: rollID, turnID: rollTurn, epoch: "live", phase: running, attempts: 7,
				mode: mode, handedOff: mode == handoffTurn}
			e.tasks[rollID] = cur
			var notice string
			e.notice = func(_, text string) { notice = text }
			e.finish(cur, turn{ID: rollTurn, Status: "failed", Error: &failure{Message: message}})
			if !strings.Contains(notice, reason) || strings.Contains(notice, "通过率") ||
				(message == context250K && strings.Contains(notice, "不支持压缩")) {
				t.Fatalf("wrong handoff reason: %q", notice)
			}
			if mode == handoffTurn {
				if e.tasks[rollID] != nil || !strings.Contains(notice, "避免重复创建") {
					t.Fatalf("repeated error did not stop the chain: %q", notice)
				}
				return
			}
			if cur.mode != newThread || cur.cause != newThread || !cur.failedAt.IsZero() || cur.due.After(time.Now().Add(time.Second)) {
				t.Fatalf("expected direct handoff, got mode=%q cause=%q due=%v", cur.mode, cur.cause, cur.due)
			}
			e.check = func(*task) {}
			e.tick(cur.due)
			e.client("turn/interrupt", rollID, "", "")
			e.checked(cur, checkResult{})
			if e.tasks[rollID] != nil {
				t.Fatal("cancelled handoff survived")
			}
		})
	}
}

func TestLimitChoiceAndHandoff(t *testing.T) {
	b, submit, _ := wireBridge(t)
	e := &b.e
	e.check = func(*task) {}
	var sent []request
	e.dispatch = func(_ *task, r request) { sent = append(sent, r) }
	submit(`{"id":11,"method":"turn/start","params":{"threadId":"` + rollID + `","input":[{"type":"text","text":"最新请求"},{"type":"image","url":"data:image/png;base64,PRIVATE"}]}}`)
	cur := e.tasks[rollID]
	cur.phase = running
	cur.turnID = rollTurn
	e.finish(cur, turn{ID: rollTurn, Status: "failed", Error: &failure{Message: "GPT 本会话累计调用已达 100 次上限"}})
	e.tick(cur.due)
	e.checked(cur, checkResult{})
	if len(sent) != 1 || sent[0].Method != "thread/compact/start" {
		t.Fatal("default limit handling must compact")
	}
	// The original request must survive a dedicated failed compaction.
	cur = e.tasks[rollID]
	cur.phase = running
	cur.turnID = "failed-compact"
	e.finish(cur, turn{ID: cur.turnID, Status: "failed", Error: &failure{Message: unsupported}})
	e.tick(cur.due)
	source := &threadInfo{ID: rollID, Cwd: t.TempDir(), Model: "m", ModelProvider: "p", ProjectID: "project"}
	e.checked(cur, checkResult{source: source})
	if len(sent) != 2 || sent[1].Method != "thread/start" {
		t.Fatal("missing fresh thread after rejected compaction")
	}
	dst := *source
	dst.ID = rollTurn
	dst.Status.Type = "idle"
	reply, _ := json.Marshal(openedThread{Thread: dst})
	e.ack(cur, true, reply)
	e.ack(cur, true, reply)
	if len(sent) != 3 || sent[2].Method != "turn/start" || e.tasks[rollID] != nil || e.tasks[rollTurn] == nil {
		t.Fatal("expected a single handoff to the new thread")
	}
	raw, _ := json.Marshal(sent[2].Params)
	if strings.Contains(string(raw), "PRIVATE") || !strings.Contains(string(raw), "最新请求") || !strings.Contains(string(raw), "codex://threads/"+rollID) {
		t.Fatal("must carry only latest user text and link")
	}
}

func TestCompactionRPCRefusal(t *testing.T) {
	for _, msg := range []string{unsupported, context250K, "HTTP 401: " + unsupported, "HTTP 401: " + context250K, "unconfirmed"} {
		b, _, _ := wireBridge(t)
		e := &b.e
		e.check = func(*task) {}
		var sent []string
		e.dispatch = func(_ *task, r request) { sent = append(sent, r.Method) }
		cur := &task{id: rollID, turnID: rollTurn, epoch: "live", phase: checking, mode: compact, cause: compact,
			userText: "request", end: &turn{ID: rollTurn, Status: "failed", Error: &failure{Message: "HTTP 413"}}}
		e.tasks[rollID] = cur
		e.checked(cur, checkResult{})
		b.private = map[string]pending{"private-1": {task: e.tasks[rollID]}}
		raw, _ := json.Marshal(map[string]any{"id": "private-1", "error": map[string]any{"message": msg}})
		if err := b.fromServer(raw); err != nil {
			t.Fatal(err)
		}
		next := e.tasks[rollID]
		if msg != unsupported && msg != context250K {
			if next != nil {
				t.Fatal("unexpected recovery from a denied or uncertain RPC")
			}
			continue
		}
		if next == nil || next.mode != newThread || next.cause != compact || next.turnID != rollTurn || next.userText != "request" || next.phase != waiting {
			t.Fatal("explicit RPC refusal must recheck the original failure and hand off")
		}
		e.tick(next.due)
		e.checked(next, checkResult{source: &threadInfo{ID: rollID, Cwd: t.TempDir(), Model: "m", ModelProvider: "p"}})
		if strings.Join(sent, ",") != "thread/compact/start,thread/start" {
			t.Fatal(sent)
		}
	}
}

func TestHandoffCancellationAndValidation(t *testing.T) {
	for _, test := range []string{"manual", "paused", "busy", "provider", "folder", "profile", "project", "rejected", "timeout", "same id", "taken", "fork", "changed setting", "moved project"} {
		t.Run(test, func(t *testing.T) {
			b, _, _ := wireBridge(t)
			e := &b.e
			e.limitMode = func() action { return newThread }
			var sent []string
			e.dispatch = func(_ *task, r request) { sent = append(sent, r.Method) }
			cur := &task{id: rollID, epoch: "live", phase: checking, mode: compact}
			e.tasks[rollID] = cur
			source := &threadInfo{ID: rollID, Cwd: t.TempDir(), Model: "m", ModelProvider: "p"}
			if test == "profile" {
				e.rememberPolicy(rollID, threadPolicy{ApprovalPolicy: json.RawMessage(`"on-request"`), ActivePermissionProfile: &struct{ ID string }{":workspace"}})
			}
			e.checked(cur, checkResult{source: source})
			dst := *source
			dst.ID = rollTurn
			dst.Status.Type = "idle"
			switch test {
			case "manual":
				e.client("turn/start", rollID, "", "")
			case "paused":
				e.enabled = func() string { return "" }
			case "busy":
				dst.Status.Type = "active"
			case "provider":
				dst.ModelProvider = "other"
			case "folder":
				dst.Cwd = t.TempDir()
			case "profile": // No active profile in the reply.
			case "project":
				dst.ProjectID = "another"
			case "timeout":
				e.tick(cur.due)
			case "same id":
				dst.ID = rollID
			case "taken":
				e.client("turn/start", dst.ID, "", "")
			case "fork":
				dst.ForkedFromID = rollID
			case "changed setting":
				e.client("thread/settings/update", rollID, "", "")
			case "moved project":
				e.server("thread/project/updated", params{ThreadID: rollID}, false)
			}
			reply, _ := json.Marshal(openedThread{Thread: dst})
			e.ack(cur, test != "rejected", reply)
			if strings.Join(sent, ",") != "thread/start" || e.tasks[rollID] == cur {
				t.Fatalf("stale or invalid handoff %v", sent)
			}
		})
	}
}
