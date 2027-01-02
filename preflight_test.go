package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOlderIndexedTurn(t *testing.T) {
	const previous = "01a2706b-1a0f-7f13-bef7-5d5e74b8dbb7"
	end := turn{ID: rollTurn, RootTurnID: rollTurn, StartedAt: 100, CompletedAt: 101}
	for _, tc := range []struct {
		name, status string
		start, end   int64
		allow        bool
	}{
		{"older interruption", "interrupted", 80, 99, true},
		{"older failure", "failed", 80, 81, true},
		{"same second within old turn", "completed", 80, 80, true},
		{"newer", "failed", 103, 104, false},
		{"overlap", "completed", 80, 101, false},
		{"tie", "completed", 80, 100, false},
		{"in flight", "inProgress", 80, 81, false},
		{"unknown", "unknown", 80, 81, false},
		{"missing start", "failed", 0, 81, false},
		{"missing completion", "failed", 80, 0, false},
		{"reversed", "failed", 80, 79, false},
	} {
		last := turn{ID: previous, Status: tc.status, StartedAt: tc.start, CompletedAt: tc.end}
		if olderIndexedTurn(last, task{turnID: rollTurn, end: &end}) != tc.allow {
			t.Errorf("unexpected order for %s", tc.name)
		}
	}
	last := turn{ID: previous, Status: "completed", StartedAt: 80, CompletedAt: 90}
	for _, bad := range []*turn{
		nil,
		{ID: previous, RootTurnID: previous, StartedAt: 100, CompletedAt: 101},
		{ID: rollTurn, StartedAt: 100, CompletedAt: 101},
		{ID: rollTurn, RootTurnID: rollTurn, StartedAt: 100},
	} {
		if olderIndexedTurn(last, task{turnID: rollTurn, end: bad}) {
			t.Error("accepted missing or inconsistent live metadata")
		}
	}
}

func TestPreflightStaleIndex(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-"+rollID+".jsonl")
	const meta = `"root_turn_id":"` + rollTurn + `","started_at":100,`
	start := strings.Replace(rollStart, `"turn_id"`, meta+`"turn_id"`, 1)
	failed := strings.Replace(rollFailed, `"turn_id"`, meta+`"completed_at":105,"turn_id"`, 1)
	rows := start + failed
	end := turn{ID: rollTurn, RootTurnID: rollTurn, Status: "failed", StartedAt: 100, CompletedAt: 105,
		Error: &failure{Message: "Upstream request failed"}}
	ticket := task{id: rollID, turnID: rollTurn, end: &end, cause: retry, composerAt: 100}
	for _, tc := range []struct {
		name, rows, state, extra string
		allow                    bool
	}{
		{"older index", rows, "systemError", "", true},
		{"automatic compaction before original input", start + rollProof +
			`{"type":"event_msg","payload":{"type":"item_completed","thread_id":"` + rollID +
			`","turn_id":"` + rollTurn + `","item":{"type":"UserMessage","id":"u"}}}` + "\n" + failed,
			"systemError", "", true},
		{"running", rows, "active", "", false},
		{"idle", rows, "idle", "", false},
		{"child", rows, "systemError", `,"parentThreadId":"parent"`, false},
		{"ephemeral", rows, "systemError", `,"ephemeral":true`, false},
		{"manual takeover", rows + strings.ReplaceAll(start, rollTurn, rollID), "systemError", "", false},
		{"abort", rows + rollAborted, "systemError", "", false},
		{"pause", rows + rollPaused, "systemError", "", false},
		{"partial", rows + "{", "systemError", "", false},
		{"different error", strings.Replace(rows, "Upstream request failed", "HTTP 403", 1), "systemError", "", false},
		{"wrong root", start + strings.Replace(failed, meta, strings.Replace(meta, rollTurn, rollID, 1), 1), "systemError", "", false},
		{"wrong start", start + strings.Replace(failed, ":100,", ":101,", 1), "systemError", "", false},
		{"wrong end", strings.Replace(rows, ":105,", ":106,", 1), "systemError", "", false},
		{"missing metadata", rollStart + rollFailed, "systemError", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeRolloutTest(t, path, rollMeta+tc.rows)
			rpc := func(_ context.Context, method string, _ any, dst any) error {
				var body string
				switch method {
				case "thread/goal/get":
					body = fmt.Sprintf(`{"goal":{"threadId":%q,"status":"blocked","updatedAt":99}}`, rollID)
				case "thread/turns/list":
					body = `{"data":[{"id":"01a2706b-1a0f-7f13-bef7-5d5e74b8dbb7","status":"interrupted","startedAt":1,"completedAt":2}]}`
				case "thread/read":
					body = fmt.Sprintf(`{"thread":{"id":%q,"path":%q,"status":{"type":%q}%s}}`, rollID, path, tc.state, tc.extra)
				default:
					t.Fatalf("unexpected RPC %q", method)
				}
				return json.Unmarshal([]byte(body), dst)
			}
			result := preflight(context.Background(), rpc, home, ticket)
			if (result.why == "") != tc.allow || result.staleIndex != tc.allow {
				t.Fatalf("unexpected preflight result: %+v", result)
			}
		})
	}
}
