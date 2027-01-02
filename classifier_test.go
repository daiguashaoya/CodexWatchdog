package main

import (
	"encoding/json"
	"testing"
)

const context250K = "当前会话上下文已达到或接近 250K 上限，请新开会话继续。此前已通过的会话不受影响，符合平台截断免计条件的短会话不计入通过率。"
const apiCallLimit = `{"error":{"code":"invalid_request_error","message":"GPT 本会话累计 API 调用次数已达 100 次上限。多子代理并发、工具调用或重试都会分别计次，不同于助手回复轮数。跨日不清零。请新开会话继续，已有合格记录不受影响。","type":"invalid_request_error"},"status":400,"type":"error"}`

func TestRecoveryClassification(t *testing.T) {
	for _, tc := range []struct {
		message, info string
		want          action
	}{
		// Upstream errors, stream drops, and non-blacklisted 400s default to retry.
		{"stream disconnected before completion: An error occurred while processing the request.", "", retry},
		{"", `{"responseStreamDisconnected":{"httpStatusCode":null}}`, retry},
		{"HTTP 503", "", retry},
		{"此模型不支持 previous_response_id，请每次发送完整对话历史（store=false）。previous_response_id is not supported for this model; please send the full conversation history.", `"badRequest"`, retry},
		{`{"error":{"code":"upstream_request_scoped","message":"previous_response_id is not available for this user","type":"invalid_request_error"},"status":400,"type":"error"}`, `"other"`, retry},
		{"HTTP 400: Invalid request: unsupported input parameter", `"badRequest"`, retry},
		{"unknown upstream error", "", retry},
		{"The maximum number of turns is 1000", "", retry},
		{"GPT 本会话累计调用已达 1000 次上限", "", retry},
		{"GPT 本会话累计调用 100 次，剩余 50 次", "", retry},
		{"GPT 本会话累计 API 调用次数已达 1000 次上限", "", retry},
		{"GPT 本会话累计 API 调用次数已达 100 次，剩余 50 次", "", retry},
		{"HTTP 429: 每分钟 API 调用次数已达 100 次上限", "", retry},
		{"当前账号累计 API 调用次数已达 100 次上限", "", retry},
		{"本会话每小时 API 调用次数已达 100 次上限", "", retry},
		{"本站不支持图片压缩", "", retry},
		{`{"error":{"code":"invalid_request_error","message":"本站不支持上下文压缩，请直接新开一个会话继续（此前已完成的轮次会自动保留计入通过率）","type":"invalid_request_error"},"status":400,"type":"error"}`, "", "newThread"},
		{"HTTP 413: 本站不支持上下文压缩，请直接新开一个会话继续", "", "newThread"},
		{"本站不支持上下文压缩，请直接新开一个会话继续", `"contextWindowExceeded"`, "newThread"},
		{"HTTP 401: 本站不支持上下文压缩，请直接新开一个会话继续", "", nothing},
		{`{"error":{"code":"invalid_request_error","message":"` + context250K + `","type":"invalid_request_error"},"status":400,"type":"error"}`, "", newThread},
		{"当前会话上下文已达到或接近250k上限, 请新开会话继续", `"contextWindowExceeded"`, newThread},
		{"HTTP 413: 当前会话上下文已达到或接近　250K 上限，请新开会话继续。", "", newThread},
		{"HTTP 403: " + context250K, "", nothing},
		{"用户取消：" + context250K, "", nothing},
		{"当前会话上下文已达到或接近 250K 上限，请压缩上下文", "", compact},
		{"当前会话上下文已达到或接近 1250K 上限，请新开会话继续", `"contextWindowExceeded"`, compact},
		{"GPT 当前会话已达 100 轮上限，请新开会话继续。", `"badRequest"`, compact},
		{"上传文件已达到或接近 250K 上限，请新开会话继续。", "", retry},
		// Turn limits and context/token window overflow trigger compact.
		{"Maximum of 100 turns exceeded", `"badRequest"`, compact},
		{"The maximum number of turns is 100. Please compact.", `"badRequest"`, compact},
		{"The maximum number of turns (100) has been reached", "", compact},
		{"已超过 100 轮对话上限", "", compact},
		{"GPT 本会话累计调用已达 100 次上限", "", compact},
		{"本会话累计调用已达到100次上限，请新建会话", "", compact},
		{apiCallLimit, `"other"`, compact},
		{"GPT 本会话累计API调用次数已达100次上限", `"badRequest"`, compact},
		{"当前会话累计　aPi\t调用 次数已达到 100 次上限。请新开会话继续。", "", compact},
		{"本对话 API 调用次数超过 100 次上限", "", compact},
		{"本会话累计 api 调用已超过 100 次上限", "", compact},
		{"当前会话模型已回复 100 轮，达到上限。Codex 请输入 /compact 压缩上下文后继续", `"badRequest"`, compact},
		{"Maximum context length is 100 tokens", "", compact},
		{"", `"contextWindowExceeded"`, compact},
		{"Your input exceeds the context window of this model", `"badRequest"`, compact},
		{"HTTP 413 Payload Too Large", "", compact},
		{"上下文过长，请压缩上下文后重试", "", compact},
		// Blacklisted errors must never auto-retry or auto-compact.
		{"", "", nothing},
		{"HTTP 401: maximum of 100 turns exceeded", "", nothing},
		{"HTTP 403: " + apiCallLimit, "", nothing},
		{"用户取消：" + apiCallLimit, "", nothing},
		{apiCallLimit, `"usageLimitExceeded"`, nothing},
		{"HTTP 402 Payment Required", "", nothing},
		{"HTTP 403: upstream request failed", "", nothing},
		{"HTTP 503: canceled by user", "", nothing},
		{"HTTP 429: insufficient_quota", "", nothing},
		{"账号余额不足，请充值", "", nothing},
		{"stream disconnected", `"misalignmentPolicyViolation"`, nothing},
		{"Your request was rejected by our content policy", "", nothing},
		{"model_not_found: gpt-99", "", nothing},
		{"sandbox failure", `"sandboxError"`, nothing},
	} {
		if got := classify(&failure{Message: tc.message, CodexErrorInfo: json.RawMessage(tc.info)}); got != tc.want {
			t.Errorf("%q / %s: got %q, want %q", tc.message, tc.info, got, tc.want)
		}
	}
}

func TestContextLimitInDetails(t *testing.T) {
	if got := classify(&failure{Message: "HTTP 400", AdditionalDetails: context250K}); got != newThread {
		t.Fatalf("got %q, want new thread", got)
	}
	if got := classify(&failure{Message: "HTTP 400", AdditionalDetails: apiCallLimit}); got != compact {
		t.Fatalf("API call limit in details: got %q, want the configured limit handler", got)
	}
}
