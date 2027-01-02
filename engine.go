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

// Only the exact goal revision observed at failure can be reactivated. Never
// send its objective or budget back to the server, or include them in notices.
type threadGoal struct {
	ThreadID, Status, Objective              string
	CreatedAt, UpdatedAt                     int64
	TokenBudget, TokensUsed, TimeUsedSeconds int64
}

type wireItem struct {
	Type, ID, Status, Phase, Text string
	Content                       json.RawMessage
	IsSteer                       bool
}

type params struct {
	ThreadID, TurnID string
	Turn             turn
	Item             wireItem
	ThreadSettings   *threadPolicy
	Status           struct {
		Type        string
		ActiveFlags []string
	}
	Thread struct {
		ID, ParentThreadID string
		Ephemeral          bool
	}
	Goal threadGoal
}
type phase int

const (
	starting phase = iota
	running
	waiting
	checking
	opening
)

type task struct {
	id, turnID, epoch, item, ackID string
	mode                           action
	phase                          phase
	attempts                       int // recoveries already dispatched for this task
	gotItem, acknowledged          bool
	// Completion can arrive before the RPC reply.
	end                *turn
	due                time.Time
	failedAt           time.Time // set only while counting down a retryable failure
	checkCompact       bool
	cause              action
	reportedTaskStatus string
	// Only the original, acknowledged composer root establishes this cutoff.
	// Automatic compactions and retries inherit it and never advance it.
	composer         bool
	composerAt       int64
	interruptedGoal  *threadGoal // turn-scoped block or confirmed automatic pause
	autoPausePending bool        // pair Desktop's automatic request with its notification
	goalActive       bool
	resumeGoalSyncs  []time.Time // each successful resume has one short-lived goal snapshot
	userText         string      // latest user text only, never written to the Watchdog log
	hasInput         bool        // an attachment-only message must not replay an older request
	awaitingProgress bool        // each successor must do work before another handoff
	source           *threadInfo // while awaiting thread/start
	compactOrigin    *task       // original failure until the compact RPC is acknowledged
}

func (t *task) pendingRecovery() bool {
	return t.phase == waiting || t.phase == checking || t.phase == opening
}

func (t *task) expireResumeSyncs(now time.Time) {
	for len(t.resumeGoalSyncs) > 0 && !now.Before(t.resumeGoalSyncs[0]) {
		t.resumeGoalSyncs = t.resumeGoalSyncs[1:]
	}
}

func (t *task) expectResumeSync() {
	now := time.Now()
	t.expireResumeSyncs(now)
	t.resumeGoalSyncs = append(t.resumeGoalSyncs, now.Add(2*time.Second))
}

// A resumed conversation with no goal emits the same notification as a
// deletion. Only consume snapshots for matching, still-live resume tickets.
func (t *task) consumeEmptyGoalSync() bool {
	t.expireResumeSyncs(time.Now())
	if len(t.resumeGoalSyncs) == 0 {
		return false
	}
	t.resumeGoalSyncs = t.resumeGoalSyncs[1:]
	return !t.goalActive && t.interruptedGoal == nil && !t.autoPausePending && t.mode != resumeGoal
}

type completedTask struct {
	task      *task
	turn      turn
	expiresAt time.Time
}
type request struct {
	Method string
	Params any
}
type engine struct {
	tasks         map[string]*task
	completed     map[string]completedTask
	ignored       map[string]struct{}
	retryDelay    func(int) time.Duration
	limitMode     func() action
	policies      map[string]threadPolicy
	nextRetryPoll time.Time
	enabled       func() string // empty when paused or the tray is gone
	notice        func(string, string)
	check         func(*task)
	dispatch      func(*task, request)
}

type retryMode string

const (
	retryFixed   retryMode = "fixed"
	retryBackoff retryMode = "backoff"
)

// attempts counts dispatched recoveries, so zero schedules the first retry.
func (mode retryMode) delay(attempts int) time.Duration {
	switch {
	case mode != retryBackoff || attempts < 2:
		return 5 * time.Second
	case attempts < 4:
		return 10 * time.Second
	case attempts < 6:
		return 30 * time.Second
	default:
		return time.Minute
	}
}

// Reactivating a goal starts its own turn. It must not be followed by turn/start.
const resumeGoal action = "resumeGoal"
const resumeIncomplete action = "resumeIncomplete"

var validID = regexp.MustCompile("(?i)^" + rolloutUUID + "$")

func (e *engine) stop(t *task, reason string) {
	if t == nil || e.tasks[t.id] != t {
		return
	}
	delete(e.tasks, t.id)
	if reason == "" && t.pendingRecovery() {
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
		delete(e.completed, id)
		e.stop(e.tasks[id], "")
		epoch := e.enabled()
		if epoch != "" {
			t := &task{id: id, phase: starting, epoch: epoch, due: time.Now().Add(45 * time.Second)}
			e.tasks[id] = t
			return t
		}
	case "turn/steer", "thread/settings/update", "thread/inject_items", "thread/metadata/update":
		delete(e.completed, id)
		if t := e.tasks[id]; t != nil && t.pendingRecovery() {
			e.stop(t, "")
		}
	case "thread/goal/set":
		delete(e.completed, id)
		t := e.tasks[id]
		if t == nil {
			return nil
		}
		t.resumeGoalSyncs = nil
		if goalStatus == "active" {
			t.goalActive = true
		}
		if goalOrigin == "automatic" && goalStatus == "paused" {
			t.autoPausePending = true
			e.recheckGoal(t)
			return nil
		}
		if t.interruptedGoal != nil || t.pendingRecovery() || (goalStatus != "" && goalStatus != "active") {
			e.stop(t, "")
		}
	case "turn/interrupt", "thread/compact/start", "thread/rollback", "thread/revert", "thread/archive", "thread/delete", "thread/unsubscribe", "thread/goal/clear", "thread/shellCommand", "review/start":
		delete(e.completed, id)
		e.stop(e.tasks[id], "")
	}
	return nil
}

// An automatic transition can race the read-only preflight. Retire its ticket
// so a verdict based on the previous goal cannot dispatch a recovery.
func (e *engine) recheckGoal(t *task) {
	if t.phase == opening {
		e.stop(t, "")
		return
	}
	if t.phase == checking {
		next := *t
		next.phase = waiting
		next.due = time.Now().Add(250 * time.Millisecond)
		e.tasks[t.id] = &next
	}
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
	if t.phase == opening {
		e.threadOpened(t, ok, result)
		return
	}
	t.compactOrigin = nil
	if !ok {
		e.stop(t, "请求未获确认，已停止自动恢复")
		return
	}
	switch t.mode {
	case resumeGoal:
		var r struct{ Goal threadGoal }
		if json.Unmarshal(result, &r) != nil || r.Goal.ThreadID != t.id || r.Goal.Status != "active" {
			e.stop(t, "目标未确认恢复，已停止自动续跑")
			return
		}
		t.goalActive = true
	case compact:
		if len(result) == 0 || string(result) == "null" {
			e.stop(t, "压缩请求未获确认")
			return
		}
	default:
		var r struct{ Turn turn }
		if json.Unmarshal(result, &r) != nil || r.Turn.ID == "" || (t.turnID != "" && t.turnID != r.Turn.ID) {
			e.stop(t, "")
			return
		}
		t.ackID = r.Turn.ID
	}
	t.acknowledged = true
	switch t.mode {
	case compact:
		e.notice(t.id, "压缩请求已受理，等待压缩完成")
	case resumeGoal:
		e.notice(t.id, "已恢复原目标，由 Codex 自动续跑")
	case handoffTurn:
		e.notice(t.id, "新对话已接手原任务")
	case retry:
		e.notice(t.id, "静默续跑请求已受理")
	}
	if t.end != nil {
		e.finish(t, *t.end)
	}
}
func (e *engine) onTurnStarted(p params) {
	if !validID.MatchString(p.ThreadID) || p.Turn.ID == "" {
		return
	}
	if prior, ok := e.completed[p.ThreadID]; ok && prior.turn.ID != p.Turn.ID {
		delete(e.completed, p.ThreadID)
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
		delete(e.completed, p.ThreadID)
		delete(e.policies, p.ThreadID)
	}
	if !isRequest && method == "thread/settings/updated" && p.ThreadSettings != nil {
		e.rememberPolicy(p.ThreadID, *p.ThreadSettings)
	}
	if isRequest || method == "thread/goal/cleared" || method == "thread/project/updated" ||
		method == "thread/reverted" || method == "thread/archived" || method == "thread/deleted" {
		delete(e.completed, p.ThreadID)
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
		if t.pendingRecovery() {
			e.stop(t, "")
		}
		return
	}
	switch method {
	case "thread/project/updated":
		if t.pendingRecovery() {
			e.stop(t, "项目归属已变化，已取消待执行的恢复")
		}
	case "thread/closed", "thread/archived", "thread/deleted", "thread/reverted":
		e.stop(t, "")
	case "thread/goal/cleared":
		if p.TurnID != "" || !t.consumeEmptyGoalSync() {
			e.stop(t, "")
		}
	case "thread/goal/updated":
		t.resumeGoalSyncs = nil
		if p.Goal.ThreadID == "" {
			p.Goal.ThreadID = p.ThreadID
		}
		if p.Goal.ThreadID != t.id {
			e.stop(t, "")
			return
		}
		// A blocked goal may subsequently be paused by Desktop. Do not
		// transfer recovery to a replacement goal or a changed budget.
		if g := t.interruptedGoal; g != nil && (g.CreatedAt != p.Goal.CreatedAt ||
			g.Objective != p.Goal.Objective || g.TokenBudget != p.Goal.TokenBudget) {
			e.stop(t, "")
			return
		}
		switch p.Goal.Status {
		case "active":
			t.goalActive = true
			if t.interruptedGoal != nil || t.pendingRecovery() {
				e.stop(t, "") // another client has already resumed the goal
				return
			}
			t.autoPausePending = false
		case "blocked":
			// The server associates an error-induced block with the failed turn.
			// An unscoped block could be a deliberate edit from another client.
			if p.TurnID == "" || p.TurnID != t.turnID || t.checkCompact {
				e.stop(t, "")
				return
			}
			t.interruptedGoal = &p.Goal
			e.recheckGoal(t)
		case "paused":
			if !t.autoPausePending || (p.TurnID != "" && p.TurnID != t.turnID) {
				e.stop(t, "")
				return
			}
			t.autoPausePending = false
			t.interruptedGoal = &p.Goal
			e.recheckGoal(t)
		default:
			e.stop(t, "")
		}
	case "thread/status/changed":
		if p.Status.Type == "notLoaded" || (p.Status.Type == "active" && t.pendingRecovery()) {
			e.stop(t, "")
		}
	case "item/started", "item/completed":
		if p.TurnID != t.turnID || t.phase != running {
			return
		}
		if t.awaitingProgress && method == "item/completed" && t.mode != compact && p.Item.showsProgress() {
			t.awaitingProgress = false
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
		} else if method == "item/completed" && p.Item.Type == "userMessage" && (t.mode != handoffTurn || p.Item.IsSteer) {
			t.userText = inputText(p.Item.Content)
			t.hasInput = true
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
			// Recheck the completed compaction before continuing immediately.
			t.checkCompact = true
			t.phase = waiting
			t.due = time.Now().Add(250 * time.Millisecond)
			return
		}
		if t.reportedTaskStatus == taskStatusIncomplete {
			e.scheduleIncomplete(t, result)
			return
		}
		message := ""
		if t.mode == resumeGoal {
			message = "目标恢复后的首轮已完成"
		} else if t.attempts > 0 {
			message = "任务已恢复并完成"
		}
		e.stop(t, message)
		if e.completed == nil {
			e.completed = make(map[string]completedTask)
		}
		snapshot := *t
		e.completed[t.id] = completedTask{task: &snapshot, turn: result, expiresAt: time.Now().Add(2 * time.Minute)}
		return
	}
	if result.Status != "failed" || result.Error == nil {
		e.stop(t, "")
		return
	}
	reason := classify(result.Error)
	if reason == nothing {
		if t.mode == compact {
			e.stop(t, "压缩失败，已停止自动恢复")
		} else {
			e.stop(t, "")
		}
		return
	}
	if t.composer && t.mode == nothing && result.RootTurnID == t.turnID && result.StartedAt > 0 {
		t.composerAt = result.StartedAt
	}
	t.cause = reason
	if reason == newThread {
		e.scheduleHandoff(t, result.Error)
		return
	}
	if t.mode == compact {
		reason = compact
	} // a failed compact must never turn into a plain continuation
	t.mode = reason
	t.phase = waiting
	t.checkCompact = false
	delay := e.retryDelay(t.attempts)
	t.failedAt = time.Now()
	t.due = t.failedAt.Add(delay)
	label := "上游请求失败，待核对后静默续跑"
	if reason == compact {
		if e.shouldOpenThread() {
			label = "待核对后开新对话接手任务"
		} else {
			label = "待核对后压缩上下文，成功后静默续跑"
		}
	}
	e.notice(t.id, fmt.Sprintf("%s（第 %d 次，%s 后）", label, t.attempts+1, delay))
}
func (e *engine) scheduleIncomplete(t *task, result turn) {
	if t.composer && t.mode == nothing && result.RootTurnID == t.turnID && result.StartedAt > 0 {
		t.composerAt = result.StartedAt
	}
	t.end = &result
	t.mode = resumeIncomplete
	t.phase = waiting
	t.checkCompact = false
	t.failedAt = time.Now()
	delay := e.retryDelay(t.attempts)
	t.due = t.failedAt.Add(delay)
	e.notice(t.id, fmt.Sprintf("任务标记为 INCOMPLETE，待核对后静默续跑（第 %d 次，%s 后）", t.attempts+1, delay))
}
func (e *engine) rollout(ev RolloutEvent) {
	if !validID.MatchString(ev.ThreadID) || ev.TurnID == "" ||
		ev.TaskStatus != taskStatusIncomplete || ev.Kind != "task_complete" {
		return
	}
	if t := e.tasks[ev.ThreadID]; t != nil {
		if t.turnID == ev.TurnID && t.phase == running {
			t.reportedTaskStatus = taskStatusIncomplete
		}
		return
	}
	completed, ok := e.completed[ev.ThreadID]
	if !ok || completed.turn.ID != ev.TurnID {
		return
	}
	delete(e.completed, ev.ThreadID)
	if e.enabled() == "" || e.enabled() != completed.task.epoch || e.tasks[ev.ThreadID] != nil {
		return
	}
	next := *completed.task
	next.reportedTaskStatus = taskStatusIncomplete
	next.end = &completed.turn
	e.tasks[ev.ThreadID] = &next
	e.scheduleIncomplete(&next, completed.turn)
}
func (e *engine) tick(now time.Time) {
	for id, completed := range e.completed {
		if !now.Before(completed.expiresAt) {
			delete(e.completed, id)
		}
	}
	if len(e.tasks) == 0 {
		return
	}
	epoch := e.enabled()
	// Pick up tray changes while waiting, and re-read at the deadline in case
	// the user just lengthened the interval. Time already waited still counts.
	poll := !now.Before(e.nextRetryPoll)
	if poll {
		e.nextRetryPoll = now.Add(time.Second)
	}
	for _, t := range e.tasks {
		if epoch == "" || t.epoch != epoch {
			e.stop(t, "")
			continue
		}
		if !t.failedAt.IsZero() && (poll || !now.Before(t.due)) {
			t.due = t.failedAt.Add(e.retryDelay(t.attempts))
		}
		if t.due.IsZero() || now.Before(t.due) {
			continue
		}
		if t.phase == waiting {
			t.failedAt = time.Time{}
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
	if !t.hasInput && t.userText == "" {
		t.userText = result.latestText
	}
	a, count := t.mode, t.attempts
	if t.checkCompact {
		a = retry
	} else {
		count++
	}
	if a == newThread || (a == compact && e.shouldOpenThread()) {
		e.openThread(t, result.source)
		return
	}
	next := &task{id: t.id, mode: a, attempts: count, phase: starting, epoch: t.epoch,
		composerAt: t.composerAt, userText: t.userText, hasInput: t.hasInput,
		goalActive: t.goalActive, awaitingProgress: t.awaitingProgress,
		due: time.Now().Add(45 * time.Second)}
	e.tasks[t.id] = next
	args := map[string]any{"threadId": t.id}
	if a == compact {
		next.interruptedGoal = t.interruptedGoal
		next.compactOrigin = t
		e.dispatch(next, request{"thread/compact/start", args})
		return
	}
	if t.interruptedGoal != nil {
		next.mode = resumeGoal
		args["origin"] = "automatic"
		args["status"] = "active"
		e.dispatch(next, request{"thread/goal/set", args})
		return
	}
	// An empty array starts a new turn without adding a userMessage to history.
	// An empty text item would still create a userMessage.
	args["input"] = []any{}
	e.dispatch(next, request{"turn/start", args})
}

// No thread/resume or alternate backend.
// Both the in-memory state and the persisted failure must still agree.
type caller func(context.Context, string, any, any) error

// A goal belongs to a thread, not necessarily to its latest turn. App Server
// timestamps are Unix seconds. A tie cannot prove the goal predates the user.
// A later independent composer turn may retry without reactivating an old goal.
func goalVeto(raw json.RawMessage, t task) string {
	if t.autoPausePending {
		return "目标自动暂停尚未确认"
	}
	if string(raw) == "null" {
		if t.interruptedGoal != nil {
			return "原目标已清除"
		}
		return ""
	}
	var g threadGoal
	if json.Unmarshal(raw, &g) != nil || g.ThreadID != t.id || g.Status == "" {
		return "目标状态响应无效"
	}
	if t.interruptedGoal != nil {
		if g != *t.interruptedGoal || (g.Status != "blocked" && g.Status != "paused") {
			return "原目标状态已变化"
		}
		if g.UpdatedAt <= 0 || (t.attempts == 0 && t.end != nil && g.UpdatedAt < t.end.StartedAt) {
			return "无法确认目标因本轮中断"
		}
		if g.TokenBudget > 0 && g.TokensUsed >= g.TokenBudget {
			return "目标已达到预算限制"
		}
		return ""
	}
	switch g.Status {
	case "active":
		return ""
	case "paused", "blocked":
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
	source     *threadInfo
	latestText string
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
	var list struct{ Data []indexedTurn }
	args := map[string]any{"threadId": t.id, "sortDirection": "desc", "limit": 1, "itemsView": "notLoaded"}
	// A user-initiated compact or server-initiated turn can have no composer
	// input. Ask only for recent summaries and never re-submit inline images.
	needText := !t.hasInput && t.userText == "" && !t.checkCompact && (t.mode == newThread || t.mode == compact)
	if needText {
		args["limit"], args["itemsView"], args["deferImages"] = 8, "summary", true
	}
	if rpc(ctx, "thread/turns/list", args, &list) != nil || len(list.Data) == 0 || (!needText && len(list.Data) != 1) {
		return checkResult{why: "无法确认最新轮次"}
	}
	last := list.Data[0].turn
	var observed *turn
	if last.ID != t.turnID {
		if !olderIndexedTurn(last, t) {
			return checkResult{why: "已有其他轮次或无法确定轮次先后"}
		}
		// Keep the original recovery ticket. Never switch to the indexed turn.
		observed = t.end
		last = *observed
	}
	if t.composerAt > 0 && t.attempts == 0 && (last.RootTurnID != last.ID || last.StartedAt != t.composerAt) {
		return checkResult{why: "无法核对手动任务的开始时间或来源"}
	}
	expected := "systemError"
	if t.checkCompact || t.mode == resumeIncomplete {
		expected = "idle"
		if last.Status != "completed" || last.Error != nil {
			if t.checkCompact {
				return checkResult{why: "压缩未成功"}
			}
			return checkResult{why: "标记的未完成轮次状态已变化"}
		}
	} else if last.Status != "failed" || t.cause == nothing || classify(last.Error) != t.cause {
		return checkResult{why: "失败状态已变化"}
	}
	var r struct{ Thread threadInfo }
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
	if err != nil || !filepath.IsLocal(rel) {
		return checkResult{why: "本地日志路径无法核对"}
	}
	if t.mode == newThread || (t.mode == compact && !t.checkCompact) {
		// The menu can change during preflight. Only a handoff depends on
		// project identity, so a lookup failure never vetoes normal compaction.
		r.Thread.resolveProject(ctx, rpc)
	}
	if t.mode == resumeIncomplete {
		if !verifyRolloutTaskStatus(path, t.id, t.turnID, taskStatusIncomplete, observed) {
			return checkResult{why: "本地日志未确认该轮的 INCOMPLETE 标记"}
		}
	} else if !verifyRollout(path, t.id, t.turnID, t.checkCompact, observed, t.interruptedGoal) {
		if observed != nil {
			return checkResult{why: "历史索引滞后，本地日志未确认最新轮次与实时事件一致"}
		}
		return checkResult{why: "本地日志未确认该轮终态"}
	}
	result := checkResult{staleIndex: observed != nil, source: &r.Thread}
	if needText && observed == nil {
		result.latestText = latestUserText(list.Data)
	}
	return result
}
