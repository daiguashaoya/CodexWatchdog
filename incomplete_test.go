package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIncompleteRolloutSchedulesAndDispatches(t *testing.T) {
	for _, order := range []string{"rollout before completion", "rollout after completion"} {
		t.Run(order, func(t *testing.T) {
			b, _, _ := wireBridge(t)
			b.e.check = func(*task) {}
			var sent []request
			b.e.dispatch = func(_ *task, req request) { sent = append(sent, req) }
			b.e.tasks[rollID] = &task{
				id: rollID, turnID: rollTurn, epoch: "live", phase: running, acknowledged: true,
				composer: true,
			}
			completed := turn{
				ID: rollTurn, RootTurnID: rollTurn, StartedAt: 100, CompletedAt: 105, Status: "completed",
			}
			event := RolloutEvent{
				ThreadID: rollID, TurnID: rollTurn, Kind: "task_complete", TaskStatus: taskStatusIncomplete,
			}

			if order == "rollout before completion" {
				b.e.rollout(event)
				b.e.server("turn/completed", params{ThreadID: rollID, Turn: completed}, false)
			} else {
				b.e.server("turn/completed", params{ThreadID: rollID, Turn: completed}, false)
				b.e.rollout(event)
			}

			cur := b.e.tasks[rollID]
			if cur == nil || cur.phase != waiting || cur.mode != resumeIncomplete {
				t.Fatalf("incomplete turn did not enter pending recovery: %+v", cur)
			}
			if cur.due.Sub(cur.failedAt) != 5*time.Second || len(sent) != 0 {
				t.Fatal("incomplete turn did not use the selected retry delay before dispatch")
			}

			b.e.tick(cur.due)
			b.e.checked(cur, checkResult{})
			if len(sent) != 1 || sent[0].Method != "turn/start" {
				t.Fatalf("expected one empty turn/start, got %+v", sent)
			}
			body, err := json.Marshal(sent[0].Params)
			if err != nil || string(body) != `{"input":[],"threadId":"`+rollID+`"}` {
				t.Fatalf("unexpected continuation params %s, %v", body, err)
			}
			if next := b.e.tasks[rollID]; next == nil || next.mode != resumeIncomplete || next.attempts != 1 {
				t.Fatalf("continuation ticket was not tracked: %+v", next)
			}
		})
	}
}

func TestIncompleteRolloutVetoesStaleOrUserOwnedTurns(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*engine)
	}{
		{
			name: "new user turn before delayed rollout",
			run: func(e *engine) {
				e.tasks[rollID] = &task{
					id: rollID, turnID: rollTurn, epoch: "live", phase: running, acknowledged: true,
				}
				e.server("turn/completed", params{ThreadID: rollID, Turn: turn{
					ID: rollTurn, Status: "completed",
				}}, false)
				e.client("turn/start", rollID, "", "")
				e.rollout(RolloutEvent{ThreadID: rollID, TurnID: rollTurn, Kind: "task_complete", TaskStatus: taskStatusIncomplete})
			},
		},
		{
			name: "user turn after rollout",
			run: func(e *engine) {
				e.server("turn/started", params{ThreadID: rollID, Turn: turn{ID: rollTurn}}, false)
				e.rollout(RolloutEvent{ThreadID: rollID, TurnID: rollTurn, Kind: "task_complete", TaskStatus: taskStatusIncomplete})
				e.client("turn/start", rollID, "", "")
			},
		},
		{
			name: "wrong turn",
			run: func(e *engine) {
				e.tasks[rollID] = &task{id: rollID, turnID: "other", epoch: "live", phase: running}
				e.rollout(RolloutEvent{ThreadID: rollID, TurnID: rollTurn, Kind: "task_complete", TaskStatus: taskStatusIncomplete})
			},
		},
		{
			name: "wrong status",
			run: func(e *engine) {
				e.tasks[rollID] = &task{id: rollID, turnID: rollTurn, epoch: "live", phase: running}
				e.rollout(RolloutEvent{ThreadID: rollID, TurnID: rollTurn, Kind: "task_complete", TaskStatus: "BLOCKED"})
			},
		},
		{
			name: "wrong event",
			run: func(e *engine) {
				e.tasks[rollID] = &task{id: rollID, turnID: rollTurn, epoch: "live", phase: running}
				e.rollout(RolloutEvent{ThreadID: rollID, TurnID: rollTurn, Kind: "turn_aborted", TaskStatus: taskStatusIncomplete})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, _ := wireBridge(t)
			tc.run(&b.e)
			if pending := b.e.tasks[rollID]; pending != nil && pending.mode == resumeIncomplete {
				t.Fatal("stale or user-owned turn scheduled an incomplete continuation")
			}
		})
	}
}

func TestIncompletePreflightRequiresCompletedIdleTurnAndFinalMarker(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "12", "13")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, rollID+".jsonl")
	const meta = `"root_turn_id":"` + rollTurn + `","started_at":100,`
	start := strings.Replace(rollStart, `"turn_id"`, meta+`"turn_id"`, 1)
	incomplete := strings.Replace(rollIncomplete, `"turn_id"`,
		`"root_turn_id":"`+rollTurn+`","started_at":100,"completed_at":105,"turn_id"`, 1)
	end := turn{
		ID: rollTurn, RootTurnID: rollTurn, StartedAt: 100, CompletedAt: 105, Status: "completed",
	}
	endJSON, err := json.Marshal(end)
	if err != nil {
		t.Fatal(err)
	}
	ticket := task{id: rollID, turnID: rollTurn, mode: resumeIncomplete, end: &end, composerAt: 100}

	for _, tc := range []struct {
		name, rows, status string
		allow              bool
	}{
		{"verified marker", start + incomplete, "idle", true},
		{"missing marker", start + rollComplete, "idle", false},
		{"wrong marker", start + strings.Replace(incomplete, "INCOMPLETE", "BLOCKED", 1), "idle", false},
		{"new user activity", start + incomplete + `{"type":"event_msg","payload":{"type":"user_message"}}` + "\n", "idle", false},
		{"failed turn", start + strings.Replace(incomplete, `"status":"completed"`, `"status":"failed"`, 1), "idle", false},
		{"active session", start + incomplete, "active", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeRolloutTest(t, path, rollMeta+tc.rows)
			rpc := func(_ context.Context, method string, _ any, dst any) error {
				var body string
				switch method {
				case "thread/goal/get":
					body = `{"goal":null}`
				case "thread/turns/list":
					body = `{"data":[` + string(endJSON) + `]}`
				case "thread/read":
					body = fmt.Sprintf(`{"thread":{"id":%q,"path":%q,"status":{"type":%q}}}`, rollID, path, tc.status)
				default:
					t.Fatalf("unexpected RPC %q", method)
				}
				return json.Unmarshal([]byte(body), dst)
			}
			result := preflight(context.Background(), rpc, home, ticket)
			if (result.why == "") != tc.allow {
				t.Fatalf("unexpected preflight result: %+v", result)
			}
		})
	}
}
