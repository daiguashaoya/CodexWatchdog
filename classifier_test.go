package main

import (
	"encoding/json"
	"testing"
)

func TestRecoveryClassification(t *testing.T) {
	for _, tc := range []struct {
		message, info string
		want          action
	}{
		{"stream disconnected before completion: An error occurred while processing the request.", "", retry},
		{"", `{"responseStreamDisconnected":{"httpStatusCode":null}}`, retry},
		{"HTTP 503", "", retry},
		{"Maximum of 100 turns exceeded", `"badRequest"`, compact},
		{"The maximum number of turns is 100. Please compact.", `"badRequest"`, compact},
		{"The maximum number of turns (100) has been reached", "", compact},
		{"已超过 100 轮对话上限", "", compact},
		{"当前会话模型已回复 100 轮，达到上限。Codex 请输入 /compact 压缩上下文后继续", `"badRequest"`, compact},
		{"HTTP 401: maximum of 100 turns exceeded", "", nothing},
		{"HTTP 403: upstream request failed", "", nothing},
		{"HTTP 503: canceled by user", "", nothing},
		{"HTTP 429: insufficient_quota", "", nothing},
		{"stream disconnected", `"misalignmentPolicyViolation"`, nothing},
		{"Maximum context length is 100 tokens", "", nothing},
		{"The maximum number of turns is 1000", "", nothing},
		{"The request contains 100 turns", "", nothing},
		{"unknown error", "", nothing},
	} {
		if got := classify(&failure{Message: tc.message, CodexErrorInfo: json.RawMessage(tc.info)}); got != tc.want {
			t.Errorf("%q / %s: got %q, want %q", tc.message, tc.info, got, tc.want)
		}
	}
}
