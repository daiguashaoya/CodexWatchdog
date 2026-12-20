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
	// Error-induced blocked/autoPaused on the failing turn must be allowed,
	// while user pauses and hard limits remain vetoed.
	if why := goalVeto(json.RawMessage(`{"threadId":"`+rollID+`","status":"blocked","updatedAt":200}`), task{id: rollID, goalBlocked: true}); why != "" {
		t.Errorf("error-blocked active goal was vetoed: %q", why)
	}
	if why := goalVeto(json.RawMessage(`{"threadId":"`+rollID+`","status":"paused","updatedAt":200}`), task{id: rollID, autoPaused: true}); why != "" {
		t.Errorf("auto-paused active goal was vetoed: %q", why)
	}
	if why := goalVeto(json.RawMessage(`{"threadId":"`+rollID+`","status":"paused","updatedAt":200}`), task{id: rollID, goalBlocked: true}); why == "" {
		t.Error("user pause after blocked goal must remain vetoed")
	}
	if why := goalVeto(json.RawMessage(`{"threadId":"`+rollID+`","status":"budgetLimited","updatedAt":200}`), task{id: rollID, goalBlocked: true}); why == "" {
		t.Error("budgetLimited goal must remain vetoed even when goalBlocked")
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
