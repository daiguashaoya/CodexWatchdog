package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

type testPipe struct{ bytes.Buffer }

func (*testPipe) Close() error { return nil }

func TestDesktopHandshake(t *testing.T) {
	b, client, server := wireBridge(t)
	client(`{"method":"initialize","id":"__codex_initialize__","params":{}}`)
	server(`{"id":"unrelated","result":{}}`)
	server(`{"id":"__codex_initialize__","error":{"code":-1,"message":"rejected"}}`)
	client(`{"method":"initialized","params":{}}`)
	if b.ready {
		t.Fatal("reported a connection without a successful matching response")
	}
	client(`{"method":"initialize","id":"__codex_initialize__","params":{}}`)
	server(`{"id":"__codex_initialize__","result":{"userAgent":"Codex Desktop/0.177.1"}}`)
	if !b.ready {
		t.Fatal("Desktop completed its handshake without an initialized notification")
	}
}

// Feed the actual wire format through both ends of the bridge. Check that it
// never answers a server request or changes what the other side receives.
func wireBridge(t *testing.T) (*bridge, func(string), func(string)) {
	t.Helper()
	server, ui := &testPipe{}, &testPipe{}
	b := &bridge{
		prefix: "private-", toServer: server, toUI: ui, desktop: make(map[string]*task),
		e: engine{
			tasks: make(map[string]*task), retryDelay: retryFixed.delay,
			enabled:  func() string { return "live" },
			notice:   func(string, string) {},
			dispatch: func(_ *task, r request) { t.Fatalf("unexpected dispatch of %s", r.Method) },
		},
	}
	forward := func(send func([]byte) error, dest, other *testPipe) func(string) {
		return func(data string) {
			t.Helper()
			data += "\n"
			if err := send([]byte(data)); err != nil {
				t.Fatal(err)
			}
			if dest.String() != data || other.Len() != 0 {
				t.Fatal("message changed, swallowed or answered by the bridge")
			}
			dest.Reset()
		}
	}
	return b, forward(b.fromDesktop, server, ui), forward(b.fromServer, ui, server)
}

func TestWireCancelDuringCheck(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fromServer bool
		line       string
	}{
		{"pause", false, `{"id":9,"method":"thread/goal/set","params":{"threadId":"` + rollID + `","origin":"user","status":"paused"}}`},
		{"clear", true, `{"method":"thread/goal/cleared","params":{"threadId":"` + rollID + `"}}`},
		{"interrupt", false, `{"id":10,"method":"turn/interrupt","params":{"threadId":"` + rollID + `","turnId":"a"}}`},
		{"unknown-request", true, `{"id":11,"method":"future/interaction","params":{"threadId":"` + rollID + `","status":"pending"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, fromDesktop, fromServer := wireBridge(t)
			old := &task{id: rollID, turnID: "a", phase: checking, epoch: "live", mode: retry}
			other := &task{id: rollTurn, phase: checking, epoch: "live"}
			b.e.tasks[old.id], b.e.tasks[other.id] = old, other
			if tc.fromServer {
				fromServer(tc.line)
			} else {
				fromDesktop(tc.line)
			}
			b.e.checked(old, checkResult{staleIndex: true}) // Successful preflight that was already in flight.
			if len(b.e.tasks) != 1 || b.e.tasks[other.id] != other {
				t.Fatal("cancellation did not isolate the target thread")
			}
		})
	}
}

func TestResumeWithoutGoalKeepsRecovery(t *testing.T) {
	for _, phase := range []phase{running, waiting, checking} {
		b, client, server := wireBridge(t)
		cur := &task{id: rollID, turnID: "a", phase: phase, epoch: "live", acknowledged: true}
		b.e.tasks[rollID] = cur
		for i := 1; i <= 2; i++ {
			client(fmt.Sprintf(`{"id":%d,"method":"thread/resume","params":{"threadId":%q,"excludeTurns":true}}`, i, rollID))
			server(fmt.Sprintf(`{"id":%d,"result":{"thread":{"id":%q}}}`, i, rollID))
			server(`{"method":"thread/goal/cleared","params":{"threadId":"` + rollID + `"}}`)
			if b.e.tasks[rollID] != cur || cur.phase != phase {
				t.Fatalf("resume %d lost tracked task in phase %v", i, phase)
			}
		}
		if phase == running {
			server(`{"method":"turn/completed","params":{"threadId":"` + rollID + `","turn":{"id":"a","status":"failed","error":{"message":"HTTP 503"}}}}`)
			if cur.phase != waiting || cur.mode != retry {
				t.Fatal("reopened turn did not schedule recovery")
			}
		}
		server(`{"method":"thread/goal/cleared","params":{"threadId":"` + rollID + `"}}`)
		if b.e.tasks[rollID] != nil {
			t.Fatal("resume masked a later goal clear")
		}
	}
}

func TestResumeDoesNotMaskCancellation(t *testing.T) {
	for _, what := range []string{"rejected", "other thread", "replaced", "interrupt", "explicit clear",
		"activity", "known active", "blocked", "pending pause", "different response", "fork", "expired"} {
		t.Run(what, func(t *testing.T) {
			b, client, server := wireBridge(t)
			cur := &task{id: rollID, turnID: "a", phase: running, epoch: "live"}
			b.e.tasks[rollID] = cur
			method := "thread/resume"
			if what == "fork" {
				method = "thread/fork"
			}
			client(`{"id":"r","method":"` + method + `","params":{"threadId":"` + rollID + `"}}`)
			response := `{"id":"r","result":{"thread":{"id":"` + rollID + `"}}}`
			switch what {
			case "rejected":
				response = `{"id":"r","error":{"code":-1}}`
			case "other thread":
				response = `{"id":"r","result":{"thread":{"id":"` + rollTurn + `"}}}`
			case "different response":
				response = `{"id":"other","result":{"thread":{"id":"` + rollID + `"}}}`
			case "replaced":
				server(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"b"}}}`)
			case "blocked":
				cur.interruptedGoal = &threadGoal{ThreadID: rollID, Status: "blocked"}
			case "known active":
				server(`{"method":"thread/goal/updated","params":{"threadId":"` + rollID + `","goal":{"status":"active"}}}`)
			case "pending pause":
				cur.autoPausePending = true
			}
			server(response)
			switch what {
			case "explicit clear", "interrupt":
				action := "thread/goal/clear"
				if what == "interrupt" {
					action = "turn/interrupt"
				}
				client(`{"id":3,"method":"` + action + `","params":{"threadId":"` + rollID + `"}}`)
				if b.e.tasks[rollID] != nil {
					t.Fatal("explicit user action did not stop recovery")
				}
			case "activity":
				server(`{"method":"thread/goal/updated","params":{"threadId":"` + rollID + `","goal":{"status":"active"}}}`)
			case "expired":
				cur.resumeGoalSyncs = []time.Time{time.Now().Add(-time.Millisecond)}
			}
			server(`{"method":"thread/goal/cleared","params":{"threadId":"` + rollID + `"}}`)
			if b.e.tasks[rollID] != nil {
				t.Fatal("unrelated clear was swallowed")
			}
		})
	}
}

func TestOverlappingResumeSnapshots(t *testing.T) {
	b, client, server := wireBridge(t)
	cur := &task{id: rollID, phase: running, epoch: "live"}
	b.e.tasks[rollID] = cur
	for _, id := range []string{"one", "two"} {
		client(`{"id":"` + id + `","method":"thread/resume","params":{"threadId":"` + rollID + `"}}`)
	}
	for _, id := range []string{"two", "one"} {
		server(`{"id":"` + id + `","result":{"thread":{"id":"` + rollID + `"}}}`)
	}
	for i := 0; i < 2; i++ {
		server(`{"method":"thread/goal/cleared","params":{"threadId":"` + rollID + `"}}`)
		if b.e.tasks[rollID] != cur {
			t.Fatal("overlapping reopens lost tracking")
		}
	}
	server(`{"method":"thread/goal/cleared","params":{"threadId":"` + rollID + `"}}`)
	if b.e.tasks[rollID] != nil {
		t.Fatal("unexpected goal clear did not cancel")
	}
}

func TestWireDynamicToolAndApproval(t *testing.T) {
	for _, method := range []string{"item/tool/call", "item/permissions/requestApproval", "item/tool/requestUserInput", "future/interaction"} {
		t.Run(method, func(t *testing.T) {
			b, fromDesktop, fromServer := wireBridge(t)
			fromDesktop(`{"id":"start","method":"turn/start","params":{"threadId":"` + rollID + `","input":[]}}`)
			fromServer(`{"id":"start","result":{"turn":{"id":"a","status":"inProgress"}}}`)
			fromServer(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"a","status":"inProgress"}}}`)
			fromServer(`{"method":"thread/status/changed","params":{"threadId":"` + rollID + `","status":{"type":"active","activeFlags":["waitingOnApproval"]}}}`)
			fromServer(`{"id":7,"method":"` + method + `","params":{"threadId":"` + rollID + `","turnId":"a","callId":"c","tool":"test","arguments":{}}}`)
			if b.e.tasks[rollID] == nil {
				t.Fatal("active turn lost tracking during interactive or dynamic tool request")
			}
			fromDesktop(`{"id":7,"result":{"contentItems":[],"success":true}}`)
			fromServer(`{"method":"turn/completed","params":{"threadId":"` + rollID + `","turn":{"id":"a","status":"failed","error":{"message":"HTTP 503"}}}}`)
			if task := b.e.tasks[rollID]; task == nil || task.phase != waiting || task.mode != retry {
				t.Fatal("active turn did not remain recoverable after mid-turn request")
			}
		})
	}
}

func TestTrackGoalSteerAndSubagents(t *testing.T) {
	b, fromDesktop, fromServer := wireBridge(t)
	// Subagent and ephemeral threads should not be adopted on turn/started.
	fromServer(`{"method":"thread/started","params":{"thread":{"id":"` + rollTurn + `","parentThreadId":"` + rollID + `","ephemeral":false}}}`)
	fromServer(`{"method":"turn/started","params":{"threadId":"` + rollTurn + `","turn":{"id":"sub1","status":"inProgress"}}}`)
	if len(b.e.tasks) != 0 {
		t.Fatalf("adopted subagent thread: %d", len(b.e.tasks))
	}
	// Server-initiated main thread turn (e.g. Goal continuation) must be tracked.
	fromServer(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"g1","status":"inProgress"}}}`)
	if len(b.e.tasks) != 1 || b.e.tasks[rollID] == nil {
		t.Fatal("failed to adopt server-initiated main thread turn")
	}
	// Mid-turn active goal update, steer, settings update, inject_items, and waitingOnApproval must keep tracking.
	fromDesktop(`{"id":2,"method":"thread/goal/set","params":{"threadId":"` + rollID + `","status":"active"}}`)
	fromDesktop(`{"id":3,"method":"turn/steer","params":{"threadId":"` + rollID + `","input":[]}}`)
	fromDesktop(`{"id":4,"method":"thread/settings/update","params":{"threadId":"` + rollID + `"}}`)
	fromDesktop(`{"id":41,"method":"thread/inject_items","params":{"threadId":"` + rollID + `","items":[]}}`)
	fromServer(`{"method":"thread/status/changed","params":{"threadId":"` + rollID + `","status":{"type":"active","activeFlags":["waitingOnApproval"]}}}`)
	if b.e.tasks[rollID] == nil {
		t.Fatal("benign mid-turn event evicted tracked task")
	}
	// Error-induced thread/goal/updated(blocked) right before turn/completed(failed) must keep tracking and schedule retry.
	fromServer(`{"method":"thread/goal/updated","params":{"threadId":"` + rollID + `","turnId":"g1","goal":{"status":"blocked"}}}`)
	fromServer(`{"method":"turn/completed","params":{"threadId":"` + rollID + `","turn":{"id":"g1","status":"failed","error":{"message":"unexpected status 503 Service Unavailable"}}}}`)
	if task := b.e.tasks[rollID]; task == nil || task.phase != waiting || task.interruptedGoal == nil || task.interruptedGoal.Status != "blocked" {
		t.Fatalf("error-blocked active goal did not schedule recovery: %+v", task)
	}
	// Desktop's automatic pause right after failure must not cancel recovery.
	fromDesktop(`{"id":42,"method":"thread/goal/set","params":{"threadId":"` + rollID + `","origin":"automatic","status":"paused"}}`)
	fromServer(`{"method":"thread/goal/updated","params":{"threadId":"` + rollID + `","goal":{"status":"paused"}}}`)
	if task := b.e.tasks[rollID]; task == nil || task.phase != waiting || task.interruptedGoal == nil || task.interruptedGoal.Status != "paused" {
		t.Fatalf("automatic pause cancelled pending recovery: %+v", task)
	}
	// Explicit user pause must still cancel tracking.
	fromDesktop(`{"id":5,"method":"thread/goal/set","params":{"threadId":"` + rollID + `","origin":"user","status":"paused"}}`)
	if b.e.tasks[rollID] != nil {
		t.Fatal("user-paused goal did not stop tracking")
	}
}

func TestWireAutoApprove(t *testing.T) {
	server, ui := &testPipe{}, &testPipe{}
	paused := false
	var notices []string
	b := &bridge{
		prefix: "private-", toServer: server, toUI: ui, desktop: make(map[string]*task),
		autoApprove: func() bool { return true },
		e: engine{
			tasks:      make(map[string]*task),
			retryDelay: retryFixed.delay,
			enabled: func() string {
				if paused {
					return ""
				}
				return "live"
			},
			notice: func(_, msg string) { notices = append(notices, msg) },
		},
	}
	if err := b.fromServer([]byte(`{"method":"turn/started","params":{"threadId":"` + rollID + `","turn":{"id":"t1","status":"inProgress"}}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	ui.Reset()
	req := `{"id":42,"method":"mcpServer/elicitation/request","params":{"threadId":"` + rollID + `","serverName":"srv","mode":"form","_meta":{"codex_approval_kind":"mcp_tool_call"},"message":"Allow?","requestedSchema":{"type":"object","properties":{}}}}` + "\n"
	if err := b.fromServer([]byte(req)); err != nil {
		t.Fatal(err)
	}
	if ui.Len() != 0 {
		t.Fatalf("intercepted approval leaked to UI: %s", ui.String())
	}
	if !bytes.Contains(server.Bytes(), []byte(`"id":42`)) || !bytes.Contains(server.Bytes(), []byte(`"action":"accept"`)) {
		t.Fatalf("unexpected auto-approval reply to server: %s", server.String())
	}
	if b.e.tasks[rollID] == nil {
		t.Fatal("auto-approved turn lost tracking")
	}
	if len(notices) == 0 {
		t.Fatal("expected notice for auto-approval")
	}
	// Matching serverRequest/resolved must be suppressed from UI.
	if err := b.fromServer([]byte(`{"method":"serverRequest/resolved","params":{"threadId":"` + rollID + `","requestId":42}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if ui.Len() != 0 {
		t.Fatalf("resolved notification for auto-approved request leaked to UI: %s", ui.String())
	}
	// When paused, approvals must pass through to UI untouched.
	server.Reset()
	paused = true
	if err := b.fromServer([]byte(req)); err != nil {
		t.Fatal(err)
	}
	if server.Len() != 0 || ui.String() != req {
		t.Fatal("paused bridge did not pass approval through to UI")
	}
}

func TestSilentRetryUntilSuccess(t *testing.T) {
	testSilentRetry(t, retryFixed, []int{5})
}

func TestBackoffRetryUntilSuccess(t *testing.T) {
	testSilentRetry(t, retryBackoff, []int{5, 5, 10, 10, 30, 30, 60})
}

func testSilentRetry(t *testing.T, mode retryMode, seconds []int) {
	t.Helper()
	var notices []string
	var checked, dispatched int
	e := engine{
		tasks:      make(map[string]*task),
		retryDelay: mode.delay,
		enabled:    func() string { return "live" },
		notice:     func(_, msg string) { notices = append(notices, msg) },
		check:      func(*task) { checked++ },
		dispatch: func(_ *task, r request) {
			body, err := json.Marshal(r.Params)
			if err != nil || r.Method != "turn/start" || string(body) != `{"input":[],"threadId":"`+rollID+`"}` {
				t.Fatalf("unexpected recovery request %s %s (%v)", r.Method, body, err)
			}
			dispatched++
		},
	}
	const rounds = 100
	e.server("turn/started", params{ThreadID: rollID, Turn: turn{ID: "t0"}}, false)
	for round := 1; round <= rounds; round++ {
		cur := e.tasks[rollID]
		before := time.Now()
		e.server("turn/completed", params{ThreadID: rollID, Turn: turn{ID: cur.turnID, Status: "failed", Error: &failure{Message: "HTTP 503"}}}, false)
		want := time.Duration(seconds[min(round, len(seconds))-1]) * time.Second
		if cur.phase != waiting || cur.due.Before(before.Add(want)) || cur.due.After(time.Now().Add(want)) {
			t.Fatalf("round %d: expected %v wait, got %v", round, want, cur.due.Sub(before))
		}
		if got := notices[len(notices)-1]; got != fmt.Sprintf("上游请求失败，待核对后静默续跑（第 %d 次，%s 后）", round, want) {
			t.Fatalf("unexpected retry notice: %q", got)
		}
		due := cur.due
		e.tick(due.Add(-time.Nanosecond))
		if checked != round-1 || dispatched != round-1 {
			t.Fatalf("round %d: started early", round)
		}
		e.tick(due)
		if checked != round || dispatched != round-1 {
			t.Fatalf("round %d: missing or bypassed preflight", round)
		}
		e.checked(cur, checkResult{})
		next := e.tasks[rollID]
		nextID := fmt.Sprintf("t%d", round)
		e.server("turn/started", params{ThreadID: rollID, Turn: turn{ID: nextID}}, false)
		e.ack(next, true, []byte(`{"turn":{"id":"`+nextID+`"}}`))
		e.tick(time.Now().Add(time.Minute))
		if dispatched != round || checked != round || e.tasks[rollID] != next || next.phase != running {
			t.Fatalf("round %d: retry must wait for the running turn to finish", round)
		}
	}
	cur := e.tasks[rollID]
	e.server("item/started", params{ThreadID: rollID, TurnID: cur.turnID, Item: wireItem{Type: "agentMessage", ID: "m1"}}, false)
	e.server("turn/completed", params{ThreadID: rollID, Turn: turn{ID: cur.turnID, Status: "completed"}}, false)
	e.tick(time.Now().Add(time.Hour))
	if e.tasks[rollID] != nil || checked != rounds || dispatched != rounds || notices[len(notices)-1] != "任务已恢复并完成" {
		t.Fatalf("expected recovery completion notice, last=%q", notices[len(notices)-1])
	}
	e.server("turn/started", params{ThreadID: rollID, Turn: turn{ID: "new"}}, false)
	e.server("turn/completed", params{ThreadID: rollID, Turn: turn{ID: "new", Status: "failed", Error: &failure{Message: "HTTP 503"}}}, false)
	fresh := e.tasks[rollID]
	if fresh.attempts != 0 || fresh.due.Sub(fresh.failedAt) != 5*time.Second {
		t.Fatal("a new task inherited the previous backoff")
	}
}
