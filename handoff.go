package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"
)

const handoffTurn action = "handoffTurn"

// Only completed work in the current conversation unlocks the next handoff.
// The generated input, reasoning, progress announcements and housekeeping
// also produce item events, even when a new conversation immediately fails.
func (item wireItem) showsProgress() bool {
	if item.ID == "" {
		return false
	}
	switch item.Type {
	case "agentMessage":
		return item.Phase != "commentary" && strings.TrimSpace(item.Text) != ""
	case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "collabAgentToolCall", "imageGeneration":
		return item.Status == "completed"
	case "webSearch", "imageView":
		return true // these items have no status field
	}
	return false
}

// A new thread starts in the same local project, without copying its history,
// tool results, images, provider errors, or previous response identifiers.
type threadInfo struct {
	ID, Path, ParentThreadID, ForkedFromID                string
	Cwd, ProjectID, Model, ModelProvider, ReasoningEffort string
	projectProblem                                        string
	Ephemeral                                             bool
	Status                                                struct{ Type string }
	Environments                                          []struct {
		EnvironmentID         string
		RuntimeWorkspaceRoots []string
	}
}

func sameDirectory(a, b string) bool {
	a, b = strings.TrimPrefix(a, `\\?\`), strings.TrimPrefix(b, `\\?\`)
	return filepath.IsAbs(a) && filepath.IsAbs(b) && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// thread/read owns the assignment. Older folder-based conversations may
// lack an ID. Match an exact project root only, never a name or path prefix.
// Inspect every page before accepting a match, since roots can be shared.
func (s *threadInfo) resolveProject(ctx context.Context, rpc caller) {
	if s.ProjectID != "" {
		return
	}
	args := map[string]any{"limit": 100}
	seen := make(map[string]bool)
	var match string
	for {
		var page struct {
			Data []struct {
				ID    string
				Roots []struct{ Path string }
			}
			NextCursor string
		}
		if rpc(ctx, "project/list", args, &page) != nil || page.Data == nil || seen[page.NextCursor] {
			s.projectProblem = "无法核对项目归属，未开新对话"
			return
		}
		for _, project := range page.Data {
			for _, root := range project.Roots {
				if !sameDirectory(s.Cwd, root.Path) {
					continue
				}
				if project.ID == "" || (match != "" && match != project.ID) {
					s.projectProblem = "无法唯一确定原目录所属项目，未开新对话"
					return
				}
				match = project.ID
			}
		}
		if page.NextCursor == "" {
			s.ProjectID = match
			return
		}
		seen[page.NextCursor] = true
		args["cursor"] = page.NextCursor
	}
}

// Use only App Server settings, never permissions parsed from chat or disk.
type threadPolicy struct {
	ApprovalPolicy          json.RawMessage
	ApprovalsReviewer       string
	ActivePermissionProfile *struct{ ID string }
	Sandbox, SandboxPolicy  json.RawMessage
	DisabledPluginIDs       []string
}

type openedThread struct {
	Thread threadInfo
	threadPolicy
}

type indexedTurn struct {
	turn
	Items []wireItem
}

func latestUserText(turns []indexedTurn) string {
	for _, indexed := range turns {
		for i := len(indexed.Items) - 1; i >= 0; i-- {
			if item := indexed.Items[i]; item.Type == "userMessage" {
				return inputText(item.Content)
			}
		}
	}
	return ""
}

func (e *engine) scheduleHandoff(t *task, err *failure) {
	reason := err.handoffReason()
	if t.awaitingProgress {
		e.stop(t, "新对话尚无工作进展就再次受限（"+reason+"），已停止，避免重复创建会话")
		return
	}
	t.mode, t.phase, t.checkCompact = newThread, waiting, false
	// Let the terminal rollout record flush. This is not a retry timer.
	t.failedAt = time.Time{}
	t.due = time.Now().Add(250 * time.Millisecond)
	e.notice(t.id, reason+"，核对后直接开新对话")
}

// Some servers reject thread/compact/start itself, before a turn exists.
// Revalidate the original failed turn with a fresh ticket, never a fabricated
// compact turn. Unknown failures and user cancellations still stop.
func (e *engine) compactRefused(t *task, raw json.RawMessage) bool {
	if t == nil || t.mode != compact || t.phase != starting || t.compactOrigin == nil || !e.live(t) {
		return false
	}
	var err failure
	if json.Unmarshal(raw, &err) != nil || classify(&err) != newThread {
		return false
	}
	original := *t.compactOrigin
	original.autoPausePending, original.interruptedGoal = t.autoPausePending, t.interruptedGoal
	e.tasks[t.id] = &original
	e.scheduleHandoff(&original, &err)
	return true
}

func (e *engine) rememberPolicy(id string, p threadPolicy) {
	if !validID.MatchString(id) || len(p.ApprovalPolicy) == 0 {
		return
	}
	if len(p.SandboxPolicy) == 0 {
		p.SandboxPolicy = p.Sandbox
	}
	if e.policies == nil {
		e.policies = make(map[string]threadPolicy)
	}
	e.policies[id] = p
}

func inputText(input json.RawMessage) string {
	var items []struct{ Type, Text string }
	if json.Unmarshal(input, &items) != nil {
		return ""
	}
	var texts []string
	for _, item := range items {
		if item.Type == "text" && strings.TrimSpace(item.Text) != "" {
			texts = append(texts, item.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func (t *task) handoffText() string {
	s := "请在当前项目中接着处理原会话的任务。先核对已有进度，避免重复执行已做过的操作。需要更多上下文时请查阅[原会话](codex://threads/" + t.id + ")。"
	if t.userText != "" {
		s += "\n\n最近的用户请求：\n" + t.userText
	}
	return s
}

func (e *engine) shouldOpenThread() bool {
	return e.limitMode != nil && e.limitMode() == newThread
}

func (e *engine) openThread(t *task, source *threadInfo) {
	if t.awaitingProgress {
		e.stop(t, "新对话尚无工作进展就再次超限，已停止，避免重复创建会话")
		return
	}
	if source == nil || source.ID != t.id || !filepath.IsAbs(source.Cwd) ||
		source.ModelProvider == "" || source.Model == "" || source.Ephemeral || source.ParentThreadID != "" {
		e.stop(t, "无法确认原项目或模型，未开新对话")
		return
	}
	if source.projectProblem != "" {
		e.stop(t, source.projectProblem)
		return
	}
	args := map[string]any{"cwd": source.Cwd, "model": source.Model, "modelProvider": source.ModelProvider,
		"ephemeral": false, "allowProviderModelFallback": false}
	if source.ProjectID != "" {
		args["projectId"] = source.ProjectID
	}
	if len(source.Environments) > 0 {
		if len(source.Environments) != 1 || source.Environments[0].EnvironmentID != "local" {
			e.stop(t, "原会话并非单一本地环境，未开新对话")
			return
		}
		if roots := source.Environments[0].RuntimeWorkspaceRoots; len(roots) > 0 {
			args["runtimeWorkspaceRoots"] = roots
		}
	}
	if p, ok := e.policies[t.id]; ok {
		args["approvalPolicy"] = p.ApprovalPolicy
		if p.ApprovalsReviewer != "" {
			args["approvalsReviewer"] = p.ApprovalsReviewer
		}
		if profile := p.ActivePermissionProfile; profile != nil && profile.ID != "" {
			args["permissions"] = profile.ID
		}
	}
	// Keep ownership with the old thread while the start RPC is outstanding.
	// A manual action or monitor change can still veto the follow-up turn.
	t.phase, t.source, t.due = opening, source, time.Now().Add(45*time.Second)
	e.dispatch(t, request{"thread/start", args})
}

func (e *engine) threadOpened(t *task, ok bool, raw json.RawMessage) {
	var r openedThread
	if !ok || json.Unmarshal(raw, &r) != nil || t.source == nil {
		e.stop(t, "创建新对话未获确认，已停止，原会话不会重试")
		return
	}
	dst, src := r.Thread, t.source
	_, ignored := e.ignored[dst.ID]
	_, completed := e.completed[dst.ID]
	if !validID.MatchString(dst.ID) || strings.EqualFold(dst.ID, t.id) || e.tasks[dst.ID] != nil ||
		ignored || completed || dst.Ephemeral || dst.ParentThreadID != "" || dst.ForkedFromID != "" ||
		dst.Status.Type != "idle" || dst.ModelProvider != src.ModelProvider || dst.Model != src.Model ||
		!sameDirectory(dst.Cwd, src.Cwd) || dst.ProjectID != src.ProjectID {
		e.stop(t, "新对话状态或项目不匹配，已取消交接")
		return
	}
	args := map[string]any{"threadId": dst.ID, "input": []any{map[string]string{"type": "text", "text": t.handoffText()}}}
	if src.ReasoningEffort != "" {
		args["effort"] = src.ReasoningEffort
	}
	if p, known := e.policies[t.id]; known {
		if profile := p.ActivePermissionProfile; profile != nil && profile.ID != "" {
			if r.ActivePermissionProfile == nil || r.ActivePermissionProfile.ID != profile.ID {
				e.stop(t, "新对话权限配置不匹配，已取消交接")
				return
			}
		} else if len(p.SandboxPolicy) > 0 && string(p.SandboxPolicy) != "null" {
			args["sandboxPolicy"] = p.SandboxPolicy
		}
		if len(p.DisabledPluginIDs) > 0 {
			args["disabledPluginIds"] = p.DisabledPluginIDs
		}
	}
	e.rememberPolicy(dst.ID, r.threadPolicy)
	delete(e.tasks, t.id)
	// Even an empty original request is authoritative. A history lookup on
	// this successor would pick up our own generated handoff as user input.
	next := &task{id: dst.ID, epoch: t.epoch, mode: handoffTurn, phase: starting, awaitingProgress: true,
		due: time.Now().Add(45 * time.Second), userText: t.userText, hasInput: true}
	e.tasks[dst.ID] = next
	e.notice(t.id, "已开新对话，正在交接至 "+dst.ID[len(dst.ID)-8:])
	e.dispatch(next, request{"turn/start", args})
}
