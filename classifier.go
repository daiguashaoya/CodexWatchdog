// Adapted from sybxxx/codex-auto-retry scripts/source/classifier.go (MIT).
// Blacklist-first recovery policy:
//  1. Never auto-recover user cancellations, auth/401/403, quota/billing/402,
//     policy/safety blocks, sandbox errors, or missing-model errors.
//  2. An explicit refusal to compact or the 250K restart notice requires a fresh thread.
//  3. Classify limits independently of the tray choice, so preflight can
//     compare the original error even after a live preference change.
//  4. Retry silently on other upstream errors, stream drops or 4xx/5xx failures.
package main

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

type action string

const (
	nothing   action = ""
	retry     action = "retry"
	compact   action = "compact"
	newThread action = "newThread"
)

type failure struct {
	Message           string
	CodexErrorInfo    json.RawMessage
	AdditionalDetails string
	Misalignment      json.RawMessage
}

var statusPattern = regexp.MustCompile(`(?i)(?:status(?: code)?|http|unexpected status)[^0-9]{0,12}([1-5][0-9]{2})`)
var turnLimit = regexp.MustCompile(`(?i)(?:\b(?:max(?:imum)?|limit|exceed(?:ed|s)?|reach(?:ed)?|more than|up to|at most|only supports?|cannot exceed|no more than)\b.{0,65}\b100[\s_-]*(?:conversation[\s_-]*)?turns?\b|\b100[\s_-]*turns?\b.{0,60}(?:limit|maximum|allowed|exceed|reach|compact|上限|限制)|\bturns?\b.{0,40}(?:max(?:imum)?|limit|exceed|greater than|at most|more than|up to|<=).{0,30}\b100\b|(?:超过|达到|上限|限制|最多).{0,22}100\s*(?:轮|回合|turns?)|100\s*(?:轮|回合).{0,18}(?:上限|限制|压缩)|\b(?:max_turns_exceeded|turn_limit_exceeded|too_many_turns|too many turns)\b|对话轮[数次].{0,12}(?:上限|限制|超限)|轮[数次]已达上限)`)

// Some providers put the limit after the noun, e.g. "maximum number of
// conversation turns (100)". Keep the number adjacent to the limit clause.
var maxTurns = regexp.MustCompile(`(?i)\bmax(?:imum)?[ _-]+(?:number of )?(?:conversation[ _-]+)?turns?\b[\s:=(\x22-]*(?:(?:is|of|allowed is)\s+)?100\b`)

// Both "累计调用" and "累计 API 调用次数" describe a per-conversation
// limit. Keep the scope adjacent so account and per-minute rates stay out.
var callLimit = regexp.MustCompile(`(?i)(?:本?会话|对话)\s*(?:累计\s*)?(?:api\s*)?调用\s*(?:次数\s*)?(?:已达(?:到)?|已超过|达到|超过)\s*100\s*次\s*上限`)
var context250KRestart = regexp.MustCompile(`当前会话上下文已达到或接近250[Kk]上限[，,。.]?请新开会话继续`)

// Only explicit handoffs override the tray choice. The provider's trailing
// accounting explanation may change and must never be copied into notices.
func (f *failure) handoffReason() string {
	text := strings.Join(strings.Fields(f.Message+" "+f.AdditionalDetails), "")
	switch {
	case context250KRestart.MatchString(text):
		return "会话上下文已达到或接近 250K 上限"
	case strings.Contains(text, "不支持上下文压缩"):
		return "上游不支持压缩"
	}
	return ""
}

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
	if text == "" && info == "" && status == 0 {
		return nothing
	}
	if isBlacklisted(text, info, status) {
		return nothing
	}
	if f.handoffReason() != "" {
		return newThread
	}
	if needsCompact(text, info, status) {
		return compact
	}
	return retry
}

func isBlacklisted(text, info string, status int) bool {
	if status == 401 || status == 402 || status == 403 {
		return true
	}
	switch info {
	case "unauthorized", "sandboxError", "modelNotFound", "usageLimitExceeded", "sessionBudgetExceeded", "apiKeySpendLimitExceeded", "projectSpendLimitExceeded", "organizationSpendLimitExceeded", "policyCapacityUnavailable", "cyberPolicy", "bioPolicy", "misalignmentPolicyViolation", "inferenceHookDenied", "tooManyDenials":
		return true
	}
	return containsAny(text,
		"cancelled", "canceled", "by user", "user interrupt", "user abort", "user stop", "turn aborted",
		"aborted by", "interrupted by", "用户停止", "用户取消", "用户中断", "手动停止", "手动取消",
		"unauthorized", "forbidden", "invalid api key", "incorrect api key", "invalid_api_key",
		"api key not found", "api key expired", "authentication required", "authentication failed",
		"invalid token", "token expired", "access denied", "permission denied", "approval required",
		"鉴权失败", "认证失败", "无权限", "访问被拒绝",
		"insufficient_quota", "quota exceeded", "billing", "credit balance", "insufficient balance",
		"out of credits", "payment required", "spend limit", "budget exceeded", "余额不足", "额度已用完", "配额已用完", "欠费",
		"policy violation", "content policy", "content_policy", "content_filter", "safety policy", "safety system",
		"moderation", "model not found", "unknown model", "model_not_found", "模型不存在")
}

func needsCompact(text, info string, status int) bool {
	if info == "contextWindowExceeded" || status == 413 {
		return true
	}
	normalized := strings.Join(strings.Fields(text), " ")
	if turnLimit.MatchString(normalized) || maxTurns.MatchString(normalized) || callLimit.MatchString(normalized) {
		return true
	}
	return containsAny(normalized,
		"context_length_exceeded", "context window", "context length", "maximum context",
		"max_tokens_exceeded", "prompt is too long", "input is too long", "request too large",
		"payload too large", "message is too long", "conversation is too long",
		"exceeds the context", "exceeded the context", "too many tokens", "token limit", "tokens exceed",
		"上下文过长", "上下文长度", "上下文窗口", "超出上下文", "超过上下文", "超出最大长度",
		"输入过长", "token 超限", "token 超过", "请压缩上下文", "请输入 /compact")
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
