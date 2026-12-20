package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// All engine mutations occur on the same goroutine as the serialized writes
// to App Server. A pointer is a single-use ticket. A user action replaces or
// removes it even when our read-only preflight RPCs are still in flight.
type turn struct {
	ID, Status, RootTurnID string
	StartedAt, CompletedAt int64
	Error                  *failure
}
type params struct {
	ThreadID, TurnID string
	Turn             turn
	Item             struct{ Type, ID string }
	Status struct {
		Type        string
		ActiveFlags []string
	}
	Thread struct {
		ID, ParentThreadID string
		Ephemeral          bool
	}
	Goal struct{ Status string }
}
type phase int

const (
	starting phase = iota
	running
	waiting
	checking
)

type task struct {
	id, turnID, epoch, item, ackID string
	mode                           action // manual (empty), retry or compact
	phase                          phase
	attempts                       int
	gotItem, acknowledged          bool
	// Completion can arrive before the RPC reply.
	end          *turn
	due          time.Time
	checkCompact bool
	cause        action
	// Only the original, acknowledged composer root establishes this cutoff.
	// Automatic compactions and retries inherit it and never advance it.
	composer    bool
	composerAt  int64
	goalBlocked bool // active goal was automatically marked blocked by this failing turn
	autoPaused  bool // Desktop automatically paused the active goal on system error
	recovered   bool // true once at least one recovery attempt was dispatched
}
type request struct {
	Method string
	Params any
}
type engine struct {
	tasks    map[string]*task
	ignored  map[string]struct{}
	base     time.Duration
	slow     time.Duration
	enabled  func() string // empty when paused or the tray is gone
	notice   func(string, string)
	check    func(*task)
	dispatch func(*task, request)
}

const defaultSlowDelay = 10 * time.Minute

var validID = regexp.MustCompile("(?i)^" + rolloutUUID + "$")

func (e *engine) stop(t *task, reason string) {
	if t == nil || e.tasks[t.id] != t {
		return
	}
	delete(e.tasks, t.id)
	if reason == "" && (t.phase == waiting || t.phase == checking) {
		reason = "待恢复任务已取消，监控或会话状态已变化"
	}
	if reason != "" {
		e.notice(t.id, reason)
	}
}
func (e *engine) client(method, id, goalStatus, goalOrigin string) *task {
	if !validID.MatchString(id) {
		return nil
	}
	switch method {
	case "turn/start":
		e.stop(e.tasks[id], "")
		epoch := e.enabled()
		if epoch != "" {
			t := &task{id: id, phase: starting, epoch: epoch, due: time.Now().Add(45 * time.Second)}
			e.tasks[id] = t
			return t
		}
	case "turn/steer", "thread/settings/update", "thread/inject_items":
		if t := e.tasks[id]; t != nil && (t.phase == waiting || t.phase == checking) {
			e.stop(t, "")
		}
	case "thread/goal/set":
		t := e.tasks[id]
		if t == nil {
			return nil
		}
		if goalOrigin == "automatic" && goalStatus == "paused" {
			t.autoPaused = true
			return nil
		}
		if t.phase == waiting || t.phase == checking || (goalStatus != "" && goalStatus != "active") {
			e.stop(t, "")
		}
	case "turn/interrupt", "thread/compact/start", "thread/rollback", "thread/revert", "thread/archive", "thread/delete", "thread/unsubscribe", "thread/goal/clear", "thread/shellCommand", "review/start":
		e.stop(e.tasks[id], "")
	}
	return nil
}
func (e *engine) live(t *task) bool {
	if t == nil || e.tasks[t.id] != t {
		return false
	}
	if t.epoch == "" || e.enabled() != t.epoch {
		e.stop(t, "")
		return false
	}
	return true
}
func (e *engine) ack(t *task, ok bool, result json.RawMessage) {
	if !e.live(t) {
		return
	}
	if !ok {
		e.stop(t, "请求未获确认，已停止自动恢复")
		return
	}
	if t.mode != compact {
		var r struct{ Turn turn }
		if json.Unmarshal(result, &r) != nil || r.Turn.ID == "" || (t.turnID != "" && t.turnID != r.Turn.ID) {
			e.stop(t, "")
			return
		}
		t.ackID = r.Turn.ID
	} else if len(result) == 0 || string(result) == "null" {
		e.stop(t, "压缩请求未获确认")
		return
	}
	t.acknowledged = true
	switch t.mode {
	case compact:
		e.notice(t.id, "压缩请求已受理，等待压缩完成")
	case retry:
		e.notice(t.id, "继续请求已受理")
	}
	if t.end != nil {
		e.finish(t, *t.end)
	}
}
func (e *engine) onTurnStarted(p params) {
	if !validID.MatchString(p.ThreadID) || p.Turn.ID == "" {
		return
	}
	if t := e.tasks[p.ThreadID]; t != nil {
		if t.phase == running && p.Turn.ID == t.turnID {
			return
		}
		if t.phase == starting && (t.ackID == "" || t.ackID == p.Turn.ID) {
			t.turnID = p.Turn.ID
			t.phase = running
			if t.mode == compact {
				t.due = time.Now().Add(10 * time.Minute)
			} else {
				t.due = time.Time{}
			}
			return
		}
		e.stop(t, "")
	}
	if _, skip := e.ignored[p.ThreadID]; skip {
		return
	}
	if epoch := e.enabled(); epoch != "" {
		e.tasks[p.ThreadID] = &task{
			id: p.ThreadID, turnID: p.Turn.ID, phase: running,
			epoch: epoch, acknowledged: true,
		}
	}
}
func (e *engine) server(method string, p params, isRequest bool) {
	if !isRequest && method == "thread/started" && validID.MatchString(p.Thread.ID) {
		if p.Thread.ParentThreadID != "" || p.Thread.Ephemeral {
			if e.ignored == nil {
				e.ignored = make(map[string]struct{})
			}
			e.ignored[p.Thread.ID] = struct{}{}
		} else {
			delete(e.ignored, p.Thread.ID)
		}
		return
	}
	if !isRequest && (method == "thread/closed" || method == "thread/archived" || method == "thread/deleted") {
		delete(e.ignored, p.ThreadID)
	}
	if !isRequest && method == "turn/started" {
		e.onTurnStarted(p)
		return
	}
	t := e.tasks[p.ThreadID]
	if t == nil {
		return
	}
	if isRequest {
		// Keep tracking active turns across dynamic tool calls and approvals.
		// Only cancel a pending retry/check ticket if an interactive request arrives.
		if t.phase == waiting || t.phase == checking {
			e.stop(t, "")
		}
		return
	}
	switch method {
	case "thread/closed", "thread/archived", "thread/deleted", "thread/reverted", "thread/goal/cleared":
		e.stop(t, "")
	case "thread/goal/updated":
		switch p.Goal.Status {
		case "active":
			t.goalBlocked = false
			t.autoPaused = false
		case "blocked":
			// App Server transitions an active goal to "blocked" right before
			// emitting turn/completed(failed) on upstream errors. Keep tracking
			// the running turn so finish() can classify and recover it.
			if t.phase == running && (p.TurnID == "" || p.TurnID == t.turnID) {
				t.goalBlocked = true
			} else {
				e.stop(t, "")
			}
		case "paused":
			if !t.autoPaused {
				e.stop(t, "")
			}
		default:
			e.stop(t, "")
		}
	case "thread/status/changed":
		if p.Status.Type == "notLoaded" || (p.Status.Type == "active" && (t.phase == waiting || t.phase == checking)) {
			e.stop(t, "")
		}
	case "item/started", "item/completed":
		if p.TurnID != t.turnID || t.phase != running {
			return
		}
		if p.Item.Type == "contextCompaction" && t.mode == compact {
			if method == "item/started" {
				t.item = p.Item.ID
			}
			if method == "item/completed" && t.item != "" && p.Item.ID == t.item {
				t.gotItem = true
			}
		} else if t.mode == compact && p.Item.Type == "userMessage" {
			e.stop(t, "")
		} else if t.mode == retry && t.attempts > 0 && p.Item.Type != "" && p.Item.Type != "userMessage" && p.Item.Type != "contextCompaction" {
			// The retry turn is genuinely making progress again; restore fast backoff
			// so a later unrelated transient fault doesn't wait for the 10-minute cooldown.
			t.attempts = 0
		}
	case "turn/completed":
		if p.Turn.ID != t.turnID || t.phase != running || t.end != nil {
			return
		}
		t.end = &p.Turn
		if !t.acknowledged {
			t.due = time.Now().Add(20 * time.Second)
			return
		}
		e.finish(t, p.Turn)
	}
}
func (e *engine) finish(t *task, result turn) {
	if !e.live(t) {
		return
	}
	if result.Status == "completed" && result.Error == nil {
		if t.mode == compact {
			if !t.gotItem {
				e.stop(t, "未收到同一轮压缩成功事件，已停止")
				return
			}
			// The compaction and its follow-up share one retry slot.
			t.checkCompact = true
			t.phase = waiting
			t.due = time.Now().Add(250 * time.Millisecond)
			return
		}
		message := ""
		if t.recovered || t.attempts > 0 {
			message = "任务已恢复并完成"
		}
		e.stop(t, message)
		return
	}
	if result.Status != "failed" || result.Error == nil {
		e.stop(t, "")
		return
	}
	reason := classify(result.Error)
	if reason == nothing {
		if t.mode == compact {
			e.stop(t, "压缩失败，未发送继续")
		} else {
			e.stop(t, "")
		}
		return
	}
	if t.composer && t.mode == nothing && result.RootTurnID == t.turnID && result.StartedAt > 0 {
		t.composerAt = result.StartedAt
	}
	t.cause = reason
	if t.mode == compact {
		reason = compact
	} // a failed compact must never turn into a plain continuation
	t.mode = reason
	t.phase = waiting
	t.checkCompact = false
	delay := e.retryDelay(t.attempts)
	t.due = time.Now().Add(delay)
	label := "上游请求失败，待核对后继续"
	if reason == compact {
		label = "待核对后压缩上下文，成功后继续"
	}
	if t.attempts < 3 {
		e.notice(t.id, fmt.Sprintf("%s（第 %d/3 次，%s 后）", label, t.attempts+1, formatDelay(delay)))
	} else {
		e.notice(t.id, fmt.Sprintf("连续失败已满 3 次，进入定时重试：%s（第 %d 次，%s 后）", label, t.attempts+1, formatDelay(delay)))
	}
}
func (e *engine) retryDelay(attempts int) time.Duration {
	if attempts < 3 {
		return e.base << attempts
	}
	if e.slow > 0 {
		return e.slow
	}
	return defaultSlowDelay
}
func formatDelay(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", d/time.Minute)
	}
	return d.String()
}
func (e *engine) tick(now time.Time) {
	if len(e.tasks) == 0 {
		return
	}
	epoch := e.enabled()
	for _, t := range e.tasks {
		if epoch == "" || t.epoch != epoch {
			e.stop(t, "")
			continue
		}
		if t.due.IsZero() || now.Before(t.due) {
			continue
		}
		if t.phase == waiting {
			t.phase = checking
			t.due = now.Add(25 * time.Second)
			e.check(t)
		} else {
			e.stop(t, "状态确认超时，已停止自动恢复")
		}
	}
}
func (e *engine) checked(t *task, result checkResult) {
	if !e.live(t) || t.phase != checking {
		return
	}
	if result.why != "" {
		e.stop(t, "未恢复，"+result.why)
		return
	}
	if result.staleIndex {
		e.notice(t.id, "历史索引滞后，已通过实时事件和本地日志核对最新轮次")
	}
	a, count := t.mode, t.attempts
	if t.checkCompact {
		a = retry
	} else {
		count++
	}
	next := &task{id: t.id, mode: a, attempts: count, phase: starting, epoch: t.epoch,
		composerAt: t.composerAt, goalBlocked: t.goalBlocked, autoPaused: t.autoPaused,
		recovered: true, due: time.Now().Add(45 * time.Second)}
	e.tasks[t.id] = next
	args := map[string]any{"threadId": t.id}
	if a == compact {
		e.dispatch(next, request{"thread/compact/start", args})
		return
	}
	args["input"] = []any{map[string]any{"type": "text", "text": "继续", "text_elements": []any{}}}
	e.dispatch(next, request{"turn/start", args})
}

// No thread/resume, no alternate backend, no permission/model overrides.
// Both the in-memory state and the persisted failure must still agree.
type caller func(context.Context, string, any, any) error

// A goal belongs to a thread, not necessarily to its latest turn. App Server
// timestamps are Unix seconds. A tie cannot prove the goal predates the user.
// Do not change the goal, reactivate it, or relax budget and usage limits.
func goalVeto(raw json.RawMessage, t task) string {
	if string(raw) == "null" {
		return ""
	}
	var g struct {
		ThreadID, Status string
		UpdatedAt        int64
	}
	if json.Unmarshal(raw, &g) != nil || g.ThreadID != t.id || g.Status == "" {
		return "目标状态响应无效"
	}
	switch g.Status {
	case "active":
		return ""
	case "paused", "blocked":
		if g.Status == "blocked" && t.goalBlocked {
			return ""
		}
		if g.Status == "paused" && t.autoPaused {
			return ""
		}
		if g.UpdatedAt > 0 && g.UpdatedAt < t.composerAt {
			return ""
		}
		if g.Status == "paused" {
			return "目标已暂停，无法确认有更晚的手动任务"
		}
		return "目标已阻塞，无法确认有更晚的手动任务"
	case "complete":
		return "目标已完成"
	case "usageLimited", "budgetLimited":
		return "目标已达到用量或预算限制"
	default:
		return "目标状态未知"
	}
}

type checkResult struct {
	why        string
	staleIndex bool
}

// A rewritten rollout can leave the paginated history index stuck on an
// earlier turn. Only trust a strictly older, finished entry as evidence of
// lag. Times have one-second resolution, so overlapping or tied turns veto.
func olderIndexedTurn(last turn, t task) bool {
	switch last.Status {
	case "completed", "failed", "interrupted":
	default:
		return false
	}
	end := t.end
	return end != nil && end.ID == t.turnID && validID.MatchString(end.ID) &&
		validID.MatchString(end.RootTurnID) && validID.MatchString(last.ID) &&
		last.StartedAt > 0 && last.CompletedAt >= last.StartedAt &&
		last.CompletedAt < end.StartedAt && end.CompletedAt >= end.StartedAt
}

func preflight(ctx context.Context, rpc caller, home string, t task) checkResult {
	id := map[string]any{"threadId": t.id}
	var g struct{ Goal json.RawMessage }
	if rpc(ctx, "thread/goal/get", id, &g) != nil {
		return checkResult{why: "查询目标状态失败（thread/goal/get）"}
	}
	if why := goalVeto(g.Goal, t); why != "" {
		return checkResult{why: why}
	}
	var list struct{ Data []turn }
	args := map[string]any{"threadId": t.id, "sortDirection": "desc", "limit": 1, "itemsView": "notLoaded"}
	if rpc(ctx, "thread/turns/list", args, &list) != nil || len(list.Data) != 1 {
		return checkResult{why: "无法确认最新轮次"}
	}
	last := list.Data[0]
	var observed *turn
	if last.ID != t.turnID {
		if !olderIndexedTurn(last, t) {
			return checkResult{why: "已有其他轮次或无法确定轮次先后"}
		}
		// Keep the original recovery ticket. Never switch to the indexed turn.
		observed = t.end
		last = *observed
	}
	if t.composerAt > 0 && !t.recovered && (last.RootTurnID != last.ID || last.StartedAt != t.composerAt) {
		return checkResult{why: "无法核对手动任务的开始时间或来源"}
	}
	expected := "systemError"
	if t.checkCompact {
		expected = "idle"
		if last.Status != "completed" || last.Error != nil {
			return checkResult{why: "压缩未成功"}
		}
	} else if last.Status != "failed" || t.cause == nothing || classify(last.Error) != t.cause {
		return checkResult{why: "失败状态已变化"}
	}
	var r struct {
		Thread struct {
			ID, Path, ParentThreadID string
			Ephemeral                bool
			Status                   struct{ Type string }
		}
	}
	if rpc(ctx, "thread/read", id, &r) != nil || r.Thread.ID != t.id {
		return checkResult{why: "会话不在可恢复状态"}
	}
	if r.Thread.ParentThreadID != "" || r.Thread.Ephemeral {
		return checkResult{why: "子代理或临时会话不自动恢复"}
	}
	if r.Thread.Status.Type != expected {
		return checkResult{why: "会话不在可恢复状态"}
	}
	path := strings.TrimPrefix(r.Thread.Path, "\\\\?\\")
	root := filepath.Join(strings.TrimPrefix(home, "\\\\?\\"), "sessions")
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) || !verifyRollout(path, t.id, t.turnID, t.checkCompact, observed) {
		if observed != nil {
			return checkResult{why: "历史索引滞后，本地日志未确认最新轮次与实时事件一致"}
		}
		return checkResult{why: "本地日志未确认该轮终态"}
	}
	return checkResult{staleIndex: observed != nil}
}
