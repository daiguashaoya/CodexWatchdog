// Adapted from sybxxx/codex-auto-retry scripts/source/classifier.go (MIT).
// Only terminal errors qualify. Unknown errors, credentials and empty success
// responses are intentionally excluded from the upstream retry policy.
package main

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

type action string

const (
	nothing action = ""
	retry   action = "retry"
	compact action = "compact"
)

type failure struct {
	Message           string
	CodexErrorInfo    json.RawMessage
	AdditionalDetails string
	Misalignment      json.RawMessage
}

var statusPattern = regexp.MustCompile(`(?i)(?:status(?: code)?|http|unexpected status)[^0-9]{0,12}([1-5][0-9]{2})`)
var turnLimit = regexp.MustCompile(`(?i)(?:\b(?:max(?:imum)?|limit|exceed(?:ed|s)?|reach(?:ed)?|more than|up to|at most|only supports?|cannot exceed|no more than)\b.{0,65}\b100[\s_-]*(?:conversation[\s_-]*)?turns?\b|\b100[\s_-]*turns?\b.{0,60}(?:limit|maximum|allowed|exceed|reach|compact|上限|限制)|\bturns?\b.{0,40}(?:max(?:imum)?|limit|exceed|greater than|at most|more than|up to|<=).{0,30}\b100\b|(?:超过|达到|上限|限制|最多).{0,22}100\s*(?:轮|回合|turns?)|100\s*(?:轮|回合).{0,18}(?:上限|限制|压缩)|\b(?:max_turns_exceeded|turn_limit_exceeded|too_many_turns)\b)`)

// Some providers put the limit after the noun, e.g. "maximum number of
// conversation turns (100)". Keep the number adjacent to the limit clause.
var maxTurns = regexp.MustCompile(`(?i)\bmax(?:imum)?[ _-]+(?:number of )?(?:conversation[ _-]+)?turns?\b[\s:=(\x22-]*(?:(?:is|of|allowed is)\s+)?100\b`)

func classify(f *failure) action {
	if f == nil || (len(f.Misalignment) > 0 && string(f.Misalignment) != "null") {
		return nothing
	}
	text := strings.ToLower(strings.TrimSpace(f.Message + " " + f.AdditionalDetails))
	var info string
	var kinds map[string]struct {
		Status *int `json:"httpStatusCode"`
	}
	_ = json.Unmarshal(f.CodexErrorInfo, &info)
	status := extractStatus(text)
	if json.Unmarshal(f.CodexErrorInfo, &kinds) == nil {
		for key, obj := range kinds {
			info = key
			if obj.Status != nil {
				status = *obj.Status
			}
		}
	}
	if containsAny(text, "cancelled", "canceled", "by user", "user interrupt", "user abort", "user stop", "turn aborted", "用户停止", "用户取消", "用户中断", "permission denied", "approval required", "policy violation", "access denied", "unauthorized", "forbidden", "invalid api key", "incorrect api key", "insufficient_quota", "quota exceeded", "billing", "content policy", "authentication required") || status == 401 || status == 403 {
		return nothing
	}
	switch info {
	case "unauthorized", "sandboxError", "modelNotFound", "usageLimitExceeded", "sessionBudgetExceeded", "apiKeySpendLimitExceeded", "projectSpendLimitExceeded", "organizationSpendLimitExceeded", "policyCapacityUnavailable", "cyberPolicy", "bioPolicy", "misalignmentPolicyViolation", "inferenceHookDenied", "tooManyDenials":
		return nothing
	}
	normalized := strings.Join(strings.Fields(text), " ")
	if turnLimit.MatchString(normalized) || maxTurns.MatchString(normalized) {
		return compact
	}
	if isCCSwitchUpstreamFailure(strings.ToLower(f.Message)) {
		return retry
	}
	if containsAny(text, "context length", "maximum context", "prompt is too long", "input is too long", "invalid_request", "invalid request", "invalid payload", "malformed", "schema error", "model not found", "unknown model", "does not exist", "unsupported parameter") {
		return nothing
	}
	switch {
	case status == 408 || status == 425 || status == 429 || status >= 500 && status <= 599:
		return retry
	case status >= 400 && status <= 499 || info == "badRequest" || info == "contextWindowExceeded":
		return nothing
	}
	switch info {
	case "responseStreamConnectionFailed", "responseStreamDisconnected", "httpConnectionFailed", "responseTooManyFailedAttempts", "rateLimitExceeded", "serverOverloaded", "flexUnavailable", "internalServerError":
		return retry
	}
	if containsAny(text,
		"connection reset", "connection refused", "connection closed", "connection error",
		"failed to connect", "could not connect", "network error", "network is unreachable", "dns error", "name resolution", "timed out", "timeout", "deadline exceeded",
		"error sending request", "upstream request failed", "transport error", "broken pipe",
		"stream disconnected", "stream closed", "stream ended", "stream interrupted", "incomplete stream", "stream terminated", "stream error", "tls handshake", "service unavailable", "bad gateway", "gateway timeout",
		"rate limit exceeded", "too many requests", "server is overloaded", "上游请求失败", "流式请求中断", "连接超时", "连接重置") {
		return retry
	}
	return nothing
}

func containsAny(text string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.Contains(text, candidate) {
			return true
		}
	}
	return false
}

func extractStatus(text string) int {
	match := statusPattern.FindStringSubmatch(text)
	if len(match) != 2 {
		return 0
	}
	status, _ := strconv.Atoi(match[1])
	return status
}

// isCCSwitchUpstreamFailure accepts only the known CC Switch wrapper for a
// recoverable upstream request failure. Other 400 responses must continue to
// follow the permanent-error policy.
func isCCSwitchUpstreamFailure(text string) bool {
	var value any
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &value); err != nil {
		return false
	}
	return matchesCCSwitchUpstreamFailure(value, 0)
}

func matchesCCSwitchUpstreamFailure(value any, depth int) bool {
	if depth > 4 {
		return false
	}
	switch typed := value.(type) {
	case map[string]any:
		code, codeOK := jsonStringField(typed, "code")
		status, statusOK := jsonStatusField(typed, "upstream_status")
		message := strings.ToLower(jsonStringFieldValue(typed, "message"))
		cause := strings.ToLower(jsonStringFieldValue(typed, "cause"))
		if codeOK && strings.EqualFold(strings.TrimSpace(code), "cc_switch_upstream_error") &&
			statusOK && status == 400 &&
			(strings.Contains(message, "upstream request failed") || strings.Contains(cause, "upstream request failed")) {
			return true
		}
		for _, child := range typed {
			if matchesCCSwitchUpstreamFailure(child, depth+1) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if matchesCCSwitchUpstreamFailure(child, depth+1) {
				return true
			}
		}
	case string:
		var nested any
		if json.Unmarshal([]byte(strings.TrimSpace(typed)), &nested) == nil {
			return matchesCCSwitchUpstreamFailure(nested, depth+1)
		}
	}
	return false
}

func jsonStringField(value map[string]any, field string) (string, bool) {
	for key, raw := range value {
		if !strings.EqualFold(key, field) {
			continue
		}
		text, ok := raw.(string)
		return text, ok
	}
	return "", false
}

func jsonStringFieldValue(value map[string]any, field string) string {
	text, _ := jsonStringField(value, field)
	return text
}

func jsonStatusField(value map[string]any, field string) (int, bool) {
	for key, raw := range value {
		if !strings.EqualFold(key, field) {
			continue
		}
		switch typed := raw.(type) {
		case float64:
			return int(typed), typed == float64(int(typed))
		case json.Number:
			status, err := strconv.Atoi(string(typed))
			return status, err == nil
		case string:
			statusText := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(typed), "http"))
			statusText = strings.TrimSpace(statusText)
			status, err := strconv.Atoi(statusText)
			return status, err == nil
		default:
			return 0, false
		}
	}
	return 0, false
}
