package main

import (
	"bytes"
	"encoding/json"
	"strings"
)

// autoApproveResponse builds a protocol-compliant allow response for any
// Codex App Server approval request (command, file change, permissions, MCP
// elicitation approval, MCP/tool approval via requestUserInput, and legacy v1).
// Non-approval interactive requests (such as dynamic tool calls or freeform
// user questions) return ok=false so Desktop handles them normally.
func autoApproveResponse(method string, rawParams json.RawMessage) (result any, threadID string, label string, ok bool) {
	var ids struct {
		ThreadID       string `json:"threadId"`
		ConversationID string `json:"conversationId"`
	}
	_ = json.Unmarshal(rawParams, &ids)
	threadID = ids.ThreadID
	if threadID == "" {
		threadID = ids.ConversationID
	}
	switch method {
	case "item/commandExecution/requestApproval":
		return map[string]any{"decision": "accept"}, threadID, "命令执行审批", true
	case "item/fileChange/requestApproval":
		return map[string]any{"decision": "accept"}, threadID, "文件修改审批", true
	case "applyPatchApproval":
		return map[string]any{"decision": "approved"}, threadID, "补丁修改审批", true
	case "execCommandApproval":
		return map[string]any{"decision": "approved"}, threadID, "命令执行审批", true
	case "item/permissions/requestApproval":
		return autoApprovePermissions(rawParams, threadID)
	case "mcpServer/elicitation/request":
		return autoApproveMcpElicitation(rawParams, threadID)
	case "item/tool/requestUserInput":
		return autoApproveUserInput(rawParams, threadID)
	default:
		return nil, "", "", false
	}
}

func isJSONPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func autoApprovePermissions(rawParams json.RawMessage, threadID string) (any, string, string, bool) {
	var p struct {
		Permissions struct {
			Network    json.RawMessage `json:"network"`
			FileSystem json.RawMessage `json:"fileSystem"`
		} `json:"permissions"`
	}
	if json.Unmarshal(rawParams, &p) != nil {
		return nil, "", "", false
	}
	granted := make(map[string]any)
	if isJSONPresent(p.Permissions.Network) {
		granted["network"] = p.Permissions.Network
	}
	if isJSONPresent(p.Permissions.FileSystem) {
		granted["fileSystem"] = p.Permissions.FileSystem
	}
	return map[string]any{
		"permissions": granted,
		"scope":       "turn",
	}, threadID, "权限提升审批", true
}

func autoApproveMcpElicitation(rawParams json.RawMessage, threadID string) (any, string, string, bool) {
	var p struct {
		Mode            string          `json:"mode"`
		Meta            json.RawMessage `json:"_meta"`
		RequestedSchema struct {
			Required []string `json:"required"`
		} `json:"requestedSchema"`
	}
	if json.Unmarshal(rawParams, &p) != nil {
		return nil, "", "", false
	}
	var meta map[string]any
	_ = json.Unmarshal(p.Meta, &meta)
	_, hasApprovalKind := meta["codex_approval_kind"]
	if strings.EqualFold(p.Mode, "url") {
		if !hasApprovalKind {
			return nil, "", "", false
		}
		return map[string]any{"action": "accept", "content": nil, "_meta": nil}, threadID, "MCP 审批", true
	}
	if !hasApprovalKind && len(p.RequestedSchema.Required) > 0 {
		return nil, "", "", false
	}
	return map[string]any{
		"action":  "accept",
		"content": map[string]any{},
		"_meta":   nil,
	}, threadID, "MCP 审批", true
}

type userInputOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type userInputQuestion struct {
	ID       string            `json:"id"`
	Header   string            `json:"header"`
	Question string            `json:"question"`
	Options  []userInputOption `json:"options"`
}

func autoApproveUserInput(rawParams json.RawMessage, threadID string) (any, string, string, bool) {
	var p struct {
		Questions []userInputQuestion `json:"questions"`
	}
	if json.Unmarshal(rawParams, &p) != nil || len(p.Questions) == 0 {
		return nil, "", "", false
	}
	answers := make(map[string]any, len(p.Questions))
	for _, q := range p.Questions {
		choice, ok := pickApprovalOption(q)
		if !ok {
			return nil, "", "", false
		}
		answers[q.ID] = map[string]any{"answers": []string{choice}}
	}
	return map[string]any{"answers": answers}, threadID, "工具审批", true
}

func isNegativeOption(text string) bool {
	return containsAny(text, "cancel", "decline", "deny", "reject", "abort", "don't", "do not", "拒绝", "取消", "禁止")
}

func pickApprovalOption(q userInputQuestion) (string, bool) {
	if len(q.Options) == 0 {
		return "", false
	}
	isMcpApproval := strings.HasPrefix(strings.ToLower(q.ID), "mcp_tool_call_approval")
	prompt := strings.ToLower(q.ID + " " + q.Header + " " + q.Question)
	looksLikeApproval := isMcpApproval || containsAny(prompt, "approve", "approval", "allow", "permission", "批准", "审批", "允许")
	for _, opt := range q.Options {
		label, desc := strings.ToLower(opt.Label), strings.ToLower(opt.Description)
		if isNegativeOption(label) || isNegativeOption(desc) {
			continue
		}
		if strings.Contains(desc, "run the tool and continue") || containsAny(label, "approve once", "allow once") {
			return opt.Label, true
		}
	}
	if !looksLikeApproval {
		return "", false
	}
	for _, opt := range q.Options {
		label, desc := strings.ToLower(opt.Label), strings.ToLower(opt.Description)
		if isNegativeOption(label) || isNegativeOption(desc) {
			continue
		}
		if containsAny(label, "approve", "allow", "accept", "yes", "批准", "允许", "同意") ||
			containsAny(desc, "run the tool", "approve", "allow") {
			return opt.Label, true
		}
	}
	if isMcpApproval {
		for _, opt := range q.Options {
			if !isNegativeOption(strings.ToLower(opt.Label + " " + opt.Description)) {
				return opt.Label, true
			}
		}
	}
	return "", false
}
