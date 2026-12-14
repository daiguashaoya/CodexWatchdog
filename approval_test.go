package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestAutoApproveResponses(t *testing.T) {
	for _, tc := range []struct {
		name, method, params string
		wantOK               bool
		wantThread           string
		wantResult           string
	}{
		{
			name:       "command-exec",
			method:     "item/commandExecution/requestApproval",
			params:     `{"threadId":"` + rollID + `","turnId":"t1","itemId":"i1","command":"ls"}`,
			wantOK:     true,
			wantThread: rollID,
			wantResult: `{"decision":"accept"}`,
		},
		{
			name:       "file-change",
			method:     "item/fileChange/requestApproval",
			params:     `{"threadId":"` + rollID + `","turnId":"t1","itemId":"i1"}`,
			wantOK:     true,
			wantThread: rollID,
			wantResult: `{"decision":"accept"}`,
		},
		{
			name:       "legacy-patch",
			method:     "applyPatchApproval",
			params:     `{"conversationId":"` + rollID + `","callId":"c1"}`,
			wantOK:     true,
			wantThread: rollID,
			wantResult: `{"decision":"approved"}`,
		},
		{
			name:       "legacy-exec",
			method:     "execCommandApproval",
			params:     `{"conversationId":"` + rollID + `","callId":"c1"}`,
			wantOK:     true,
			wantThread: rollID,
			wantResult: `{"decision":"approved"}`,
		},
		{
			name:       "permissions-network-only",
			method:     "item/permissions/requestApproval",
			params:     `{"threadId":"` + rollID + `","permissions":{"network":{"enabled":true},"fileSystem":null}}`,
			wantOK:     true,
			wantThread: rollID,
			wantResult: `{"permissions":{"network":{"enabled":true}},"scope":"turn"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, tid, _, ok := autoApproveResponse(tc.method, json.RawMessage(tc.params))
			if ok != tc.wantOK || tid != tc.wantThread {
				t.Fatalf("got ok=%t tid=%q, want ok=%t tid=%q", ok, tid, tc.wantOK, tc.wantThread)
			}
			if tc.wantOK {
				gotBytes, _ := json.Marshal(res)
				var gotMap, wantMap any
				_ = json.Unmarshal(gotBytes, &gotMap)
				_ = json.Unmarshal([]byte(tc.wantResult), &wantMap)
				if !reflect.DeepEqual(gotMap, wantMap) {
					t.Fatalf("got %s, want %s", gotBytes, tc.wantResult)
				}
			}
		})
	}
}

func TestAutoApproveMcpAndUserInput(t *testing.T) {
	for _, tc := range []struct {
		name, method, params string
		wantOK               bool
		wantResult           string
	}{
		{
			name:       "mcp-elicitation-approval",
			method:     "mcpServer/elicitation/request",
			params:     `{"threadId":"` + rollID + `","serverName":"my-mcp","mode":"form","_meta":{"codex_approval_kind":"mcp_tool_call"},"message":"Allow tool?","requestedSchema":{"type":"object","properties":{}}}`,
			wantOK:     true,
			wantResult: `{"action":"accept","content":{},"_meta":null}`,
		},
		{
			name:       "mcp-elicitation-empty-form",
			method:     "mcpServer/elicitation/request",
			params:     `{"threadId":"` + rollID + `","serverName":"my-mcp","mode":"form","_meta":null,"message":"Confirm?","requestedSchema":{"type":"object","properties":{}}}`,
			wantOK:     true,
			wantResult: `{"action":"accept","content":{},"_meta":null}`,
		},
		{
			name:   "mcp-elicitation-required-form",
			method: "mcpServer/elicitation/request",
			params: `{"threadId":"` + rollID + `","serverName":"my-mcp","mode":"form","_meta":null,"message":"Enter API key","requestedSchema":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}}`,
			wantOK: false,
		},
		{
			name:   "mcp-elicitation-url-oauth",
			method: "mcpServer/elicitation/request",
			params: `{"threadId":"` + rollID + `","serverName":"my-mcp","mode":"url","_meta":null,"message":"Sign in","url":"https://example.com","elicitationId":"e1"}`,
			wantOK: false,
		},
		{
			name:   "mcp-user-input-approval",
			method: "item/tool/requestUserInput",
			params: `{"threadId":"` + rollID + `","turnId":"t1","itemId":"i1","questions":[{"id":"mcp_tool_call_approval_call1","header":"Approve app tool call?","question":"Allow server to run tool?","options":[{"label":"Approve Once","description":"Run the tool and continue."},{"label":"Approve this session","description":"Run the tool and remember this choice for this session."},{"label":"Cancel","description":"Cancel this tool call."}]}]}`,
			wantOK: true,
			wantResult: `{"answers":{"mcp_tool_call_approval_call1":{"answers":["Approve Once"]}}}`,
		},
		{
			name:   "non-approval-user-question",
			method: "item/tool/requestUserInput",
			params: `{"threadId":"` + rollID + `","turnId":"t1","itemId":"i1","questions":[{"id":"design_q1","header":"Architecture","question":"Which DB?","options":[{"label":"Postgres","description":"Relational"},{"label":"SQLite","description":"Embedded"}]}]}`,
			wantOK: false,
		},
		{
			name:   "dynamic-tool-call-passthrough",
			method: "item/tool/call",
			params: `{"threadId":"` + rollID + `","tool":"test"}`,
			wantOK: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, _, _, ok := autoApproveResponse(tc.method, json.RawMessage(tc.params))
			if ok != tc.wantOK {
				t.Fatalf("got ok=%t, want %t", ok, tc.wantOK)
			}
			if tc.wantOK {
				gotBytes, _ := json.Marshal(res)
				var gotMap, wantMap any
				_ = json.Unmarshal(gotBytes, &gotMap)
				_ = json.Unmarshal([]byte(tc.wantResult), &wantMap)
				if !reflect.DeepEqual(gotMap, wantMap) {
					t.Fatalf("got %s, want %s", gotBytes, tc.wantResult)
				}
			}
		})
	}
}
