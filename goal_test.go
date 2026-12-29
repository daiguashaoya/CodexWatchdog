package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestGoalVeto(t *testing.T) {
	for _, tc := range []struct {
		status           string
		updated, started int64
		allow            bool
	}{
		{"paused", 99, 100, true},
		{"blocked", 99, 100, true},
		{"paused", 100, 100, false},
		{"blocked", 101, 100, false},
		{"paused", 0, 100, false},
		{"blocked", 99, 0, false},
		{"usageLimited", 99, 100, false},
		{"budgetLimited", 99, 100, false},
		{"complete", 99, 100, false},
		{"unknown", 99, 100, false},
		{"active", 100, 0, true},
	} {
		raw := fmt.Sprintf(`{"threadId":%q,"status":%q,"updatedAt":%d}`, rollID, tc.status, tc.updated)
		why := goalVeto(json.RawMessage(raw), task{id: rollID, composerAt: tc.started})
		if (why == "") != tc.allow {
			t.Errorf("unexpected result for %+v: %q", tc, why)
		}
	}
	for _, raw := range []string{"", "{}", `{"threadId":"other","status":"active"}`,
		`{"status":"paused","updatedAt":2}`, `{"threadId":"` + rollID + `","status":"paused","updatedAt":"1"}`} {
		if goalVeto(json.RawMessage(raw), task{id: rollID, composerAt: 100}) == "" {
			t.Errorf("invalid goal accepted: %q", raw)
		}
	}
	if goalVeto(json.RawMessage("null"), task{id: rollID}) != "" {
		t.Error("explicit goal:null must allow ordinary threads")
	}
	for _, status := range []string{"blocked", "paused"} {
		goal := threadGoal{ThreadID: rollID, Status: status, UpdatedAt: 200}
		ticket := task{id: rollID, interruptedGoal: &goal}
		raw := fmt.Sprintf(`{"threadId":%q,"status":%q,"updatedAt":200}`, rollID, status)
		if why := goalVeto(json.RawMessage(raw), ticket); why != "" {
			t.Errorf("error-induced %s was vetoed: %q", status, why)
		}
		ticket.end = &turn{StartedAt: 201}
		if goalVeto(json.RawMessage(raw), ticket) == "" {
			t.Error("goal already inactive before the failed turn")
		}
		ticket.end = nil
		for _, changed := range []string{"null", strings.Replace(raw, ":200", ":201", 1),
			strings.Replace(raw, `"status"`, `"objective":"replacement","status"`, 1),
			strings.Replace(raw, status, "complete", 1), strings.Replace(raw, status, "budgetLimited", 1),
			strings.Replace(raw, status, "usageLimited", 1), strings.Replace(raw, status, "active", 1)} {
			if goalVeto(json.RawMessage(changed), ticket) == "" {
				t.Errorf("changed goal allowed: %s", changed)
			}
		}
		goal.TokenBudget, goal.TokensUsed = 100, 100
		limited, _ := json.Marshal(goal)
		if goalVeto(limited, ticket) == "" {
			t.Error("exhausted goal budget allowed")
		}
	}
}

func TestInterruptedGoalCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, method, status, turnID string
	}{
		{"unscoped block", "thread/goal/updated", "blocked", ""},
		{"other turn", "thread/goal/updated", "blocked", "other"},
		{"unconfirmed pause", "thread/goal/updated", "paused", ""},
		{"already resumed", "thread/goal/updated", "active", ""},
		{"usage", "thread/goal/updated", "usageLimited", ""},
		{"budget", "thread/goal/updated", "budgetLimited", ""},
		{"completed", "thread/goal/updated", "complete", ""},
		{"cleared", "thread/goal/cleared", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, _ := wireBridge(t)
			cur := &task{id: rollID, turnID: "a", phase: checking, epoch: "live", mode: retry,
				interruptedGoal: &threadGoal{ThreadID: rollID, Status: "blocked"}}
			b.e.tasks[rollID] = cur
			b.e.server(tc.method, params{ThreadID: rollID, TurnID: tc.turnID, Goal: threadGoal{Status: tc.status}}, false)
			b.e.checked(cur, checkResult{})
			if b.e.tasks[rollID] != nil {
				t.Fatal("goal transition did not cancel recovery")
			}
		})
	}
}

func TestGoalRecoveryDispatch(t *testing.T) {
	for _, tc := range []struct {
		name              string
		pause, compacting bool
	}{
		{"blocked", false, false}, {"automatic pause", true, false}, {"pause then compact", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, client, server := wireBridge(t)
			b.e.check = func(*task) {}
			var sent []request
			b.e.dispatch = func(_ *task, r request) { sent = append(sent, r) }
			server(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"a"}}}`)
			server(`{"method":"thread/goal/updated","params":{"threadId":"` + rollID + `","turnId":"a","goal":{"threadId":"` + rollID + `","status":"blocked"}}}`)
			fault := "HTTP 503"
			if tc.compacting {
				fault = "context_length_exceeded"
			}
			server(`{"method":"turn/completed","params":{"threadId":"` + rollID + `","turn":{"id":"a","status":"failed","error":{"message":"` + fault + `"}}}}`)
			cur := b.e.tasks[rollID]
			b.e.tick(cur.due)
			if tc.pause {
				client(`{"id":8,"method":"thread/goal/set","params":{"threadId":"` + rollID + `","origin":"automatic","status":"paused"}}`)
				server(`{"method":"thread/goal/updated","params":{"threadId":"` + rollID + `","goal":{"threadId":"` + rollID + `","status":"paused"}}}`)
				b.e.checked(cur, checkResult{})
				if len(sent) != 0 {
					t.Fatal("stale preflight dispatched during goal transition")
				}
				cur = b.e.tasks[rollID]
				b.e.tick(cur.due)
			}
			b.e.checked(cur, checkResult{})
			if tc.compacting {
				if len(sent) != 1 || sent[0].Method != "thread/compact/start" {
					t.Fatal("goal reactivated before compaction")
				}
				sent = nil
				cur = b.e.tasks[rollID]
				b.e.ack(cur, true, []byte(`{}`))
				server(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"c"}}}`)
				for _, event := range []string{"started", "completed"} {
					server(`{"method":"item/` + event + `","params":{"threadId":"` + rollID + `","turnId":"c","item":{"type":"contextCompaction","id":"item"}}}`)
				}
				server(`{"method":"turn/completed","params":{"threadId":"` + rollID + `","turn":{"id":"c","status":"completed"}}}`)
				b.e.tick(cur.due)
				b.e.checked(cur, checkResult{})
			}
			if len(sent) != 1 || sent[0].Method != "thread/goal/set" {
				t.Fatalf("expected exactly one goal activation, got %v", sent)
			}
			body, _ := json.Marshal(sent[0].Params)
			if string(body) != `{"origin":"automatic","status":"active","threadId":"`+rollID+`"}` {
				t.Fatalf("unexpected goal write %s", body)
			}
			// A fast server can finish the new turn before acknowledging goal/set.
			next := b.e.tasks[rollID]
			server(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"b"}}}`)
			server(`{"method":"turn/completed","params":{"threadId":"` + rollID + `","turn":{"id":"b","status":"completed"}}}`)
			if b.e.tasks[rollID] != next || next.acknowledged || next.interruptedGoal != nil {
				t.Fatal("lost turn or inherited stale reactivation evidence")
			}
			b.e.ack(next, true, []byte(`{"goal":{"threadId":"`+rollID+`","status":"active"}}`))
			b.e.tick(time.Now().Add(time.Minute))
			if b.e.tasks[rollID] != nil || len(sent) != 1 {
				t.Fatal("duplicate turn after goal activation")
			}
		})
	}
}

func TestGoalRecoveryRejected(t *testing.T) {
	for _, response := range []string{"", `{}`, `{"goal":{"threadId":"other","status":"active"}}`,
		`{"goal":{"threadId":"` + rollID + `","status":"paused"}}`} {
		b, _, _ := wireBridge(t)
		cur := &task{id: rollID, epoch: "live", mode: resumeGoal, phase: starting}
		b.e.tasks[rollID] = cur
		b.e.ack(cur, response != "", []byte(response))
		if b.e.tasks[rollID] != nil {
			t.Fatalf("invalid goal activation accepted: %s", response)
		}
	}
}

func TestBackoffThroughCompactionAndGoalResume(t *testing.T) {
	b, _, _ := wireBridge(t)
	e := &b.e
	e.retryDelay = retryBackoff.delay
	e.check = func(*task) {}
	var sent []string
	e.dispatch = func(_ *task, r request) { sent = append(sent, r.Method) }
	goal := threadGoal{ThreadID: rollID, Status: "blocked"}
	cur := &task{id: rollID, epoch: "live", phase: running, attempts: 2, mode: compact, interruptedGoal: &goal}
	e.tasks[rollID] = cur
	e.finish(cur, turn{Status: "failed", Error: &failure{Message: "HTTP 503"}})
	if cur.due.Sub(cur.failedAt) != 10*time.Second {
		t.Fatal("failed compaction did not use backoff")
	}
	e.tick(cur.due)
	e.checked(cur, checkResult{})
	cur = e.tasks[rollID]
	if len(sent) != 1 || sent[0] != "thread/compact/start" || cur.attempts != 3 {
		t.Fatal("failed compaction must retry compaction only")
	}
	cur.gotItem = true
	before := time.Now()
	e.finish(cur, turn{Status: "completed"})
	if cur.due.Before(before.Add(250*time.Millisecond)) || cur.due.After(time.Now().Add(250*time.Millisecond)) {
		t.Fatal("successful compaction must not incur a retry delay")
	}
	e.tick(cur.due)
	e.checked(cur, checkResult{})
	cur = e.tasks[rollID]
	if len(sent) != 2 || sent[1] != "thread/goal/set" || cur.attempts != 3 {
		t.Fatal("post-compaction goal activation counted as another retry")
	}
	e.finish(cur, turn{Status: "failed", Error: &failure{Message: "HTTP 503"}})
	if cur.due.Sub(cur.failedAt) != 10*time.Second {
		t.Fatal("failed goal continuation lost the original task's retry count")
	}
}

func TestComposerRootOnly(t *testing.T) {
	for _, tc := range []struct {
		name, origin, root string
		want               int64
	}{
		{"composer", `"turnTrigger":"composer"`, "a", 100},
		{"automatic", `"turnTrigger":"goal"`, "a", 0},
		{"unknown", `"turnTrigger":null`, "a", 0},
		{"child", `"turnTrigger":"composer","parentTurnId":"x"`, "a", 0},
		{"foreign-root", `"turnTrigger":"composer"`, "x", 0},
		{"missing-root", `"turnTrigger":"composer"`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, client, server := wireBridge(t)
			client(`{"method":"turn/start","id":1,"params":{"threadId":"` + rollID + `",` + tc.origin + `,"input":[{"type":"text","text":"test"}]}}`)
			server(`{"id":1,"result":{"turn":{"id":"a","startedAt":null}}}`)
			server(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"a"}}}`)
			server(`{"method":"turn/completed","params":{"threadId":"` + rollID + `","turn":{"id":"a","rootTurnId":"` + tc.root + `","startedAt":100,"status":"failed","error":{"message":"HTTP 503"}}}}`)
			first := b.e.tasks[rollID]
			if first == nil || first.composerAt != tc.want || first.phase != waiting {
				t.Fatal("unexpected initial retry eligibility")
			}
			b.e.check = func(*task) {}
			b.e.dispatch = func(_ *task, r request) {
				if r.Method != "turn/start" {
					t.Fatal("wrong action")
				}
			}
			b.e.tick(first.due.Add(time.Second))
			b.e.checked(first, checkResult{})
			next := b.e.tasks[rollID]
			if next == nil || next == first || next.composer || next.composerAt != tc.want {
				t.Fatal("retry must inherit only the original cutoff")
			}
			server(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"b"}}}`)
			b.e.ack(next, true, json.RawMessage(`{"turn":{"id":"b"}}`))
			server(`{"method":"turn/completed","params":{"threadId":"` + rollID + `","turn":{"id":"b","rootTurnId":"b","startedAt":200,"status":"failed","error":{"message":"HTTP 503"}}}}`)
			if next.phase != waiting || next.composerAt != tc.want {
				t.Error("automatic retry moved the cutoff past a possible pause")
			}
		})
	}
}

func TestGoalPreflightErrors(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"", "查询目标状态失败"},
		{"{}", "目标状态响应无效"},
		{`{"goal":null}`, "无法确认最新轮次"},
		{`{"goal":{"threadId":"` + rollID + `","updatedAt":99,"status":"blocked"}}`, "无法确认最新轮次"},
		{`{"goal":{"threadId":"` + rollID + `","updatedAt":100,"status":"paused"}}`, "目标已暂停"},
	} {
		rpc := func(_ context.Context, method string, _ any, dst any) error {
			if method != "thread/goal/get" || tc.body == "" {
				return errors.New("unavailable")
			}
			return json.Unmarshal([]byte(tc.body), dst)
		}
		why := preflight(context.Background(), rpc, "", task{id: rollID, composerAt: 100}).why
		if !strings.Contains(why, tc.want) {
			t.Errorf("unexpected veto %q, expected %q", why, tc.want)
		}
	}
}
