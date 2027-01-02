package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Unlike the upstream WebSocket client this transport shares the Desktop's
// existing stdio session. No listener, second server or extra subscription.
// Forward original bytes including unknown methods. Only consume replies with
// our private random ID namespace, never server-initiated requests.
type rpcHeader struct {
	ID     json.RawMessage
	Method string
}

// Keep routing independent from notification schemas (goal/set uses a
// string status). ProjectID distinguishes an actual move from a Git refresh.
type routedRequest struct {
	rpcHeader
	Params struct {
		ThreadID  string
		ProjectID *string
	}
}

type envelope struct {
	rpcHeader
	Params        params
	Result, Error json.RawMessage
}

func (m envelope) ok() bool {
	return (len(m.Error) == 0 || string(m.Error) == "null") && len(m.Result) > 0
}
func (m rpcHeader) hasID() bool { return len(m.ID) > 0 && string(m.ID) != "null" }
func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("randomness unavailable")
	}
	return hex.EncodeToString(b[:])
}

type query struct {
	request
	reply chan envelope
	ctx   context.Context
}
type verdict struct {
	t      *task
	result checkResult
}
type pending struct {
	query *query
	task  *task
}
type bridge struct {
	ctx          context.Context
	cancel       context.CancelFunc
	e            engine
	home, prefix string
	seq          int64
	client       chan []byte
	server       chan []byte
	queries      chan *query
	checked      chan verdict
	rollouts     chan RolloutEvent
	private      map[string]pending
	desktop      map[string]*task
	threadOpens  map[string]*task // only a resume can reference a live recovery ticket
	toServer     io.WriteCloser
	toUI         io.Writer
	initializeID string
	ready        bool
	autoApprove  func() bool
	autoApproved map[string]time.Time
}

func stream(ctx context.Context, r io.Reader, out chan []byte) {
	defer close(out)
	reader := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			select {
			case out <- line:
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			return
		}
	}
}
func (b *bridge) rpc(ctx context.Context, method string, args, dst any) error {
	q := &query{request{method, args}, make(chan envelope, 1), ctx}
	select {
	case b.queries <- q:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case m := <-q.reply:
		if !m.ok() || string(m.Result) == "null" {
			return errors.New("RPC rejected")
		}
		return json.Unmarshal(m.Result, dst)
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *bridge) startCheck(t *task) {
	snapshot := *t
	go func() {
		ctx, cancel := context.WithTimeout(b.ctx, 18*time.Second)
		defer cancel()
		result := preflight(ctx, b.rpc, b.home, snapshot)
		select {
		case b.checked <- verdict{t, result}:
		case <-b.ctx.Done():
		}
	}()
}
func (b *bridge) send(req request, p pending) {
	b.seq++
	id := fmt.Sprintf("%s%d", b.prefix, b.seq)
	line, err := json.Marshal(map[string]any{"id": id, "method": req.Method, "params": req.Params})
	if err != nil {
		b.cancel()
		return
	}
	b.private[id] = p
	if _, err = b.toServer.Write(append(line, '\n')); err != nil {
		b.cancel()
	}
}
func (b *bridge) fromDesktop(line []byte) error {
	var m routedRequest
	if json.Unmarshal(line, &m) == nil && m.Method != "" &&
		(m.Method != "thread/metadata/update" || m.Params.ProjectID != nil) {
		if m.Method == "initialize" && m.hasID() && !b.ready {
			b.initializeID = string(m.ID)
		}
		if m.hasID() && (m.Method == "thread/start" || m.Method == "thread/resume" || m.Method == "thread/fork") {
			if b.threadOpens == nil {
				b.threadOpens = make(map[string]*task)
			}
			var resumed *task
			if m.Method == "thread/resume" {
				resumed = b.e.tasks[m.Params.ThreadID]
			}
			b.threadOpens[string(m.ID)] = resumed
		}
		var goalStatus, goalOrigin string
		if m.Method == "thread/goal/set" {
			var gs struct {
				Params struct{ Status, Origin string }
			}
			if json.Unmarshal(line, &gs) == nil {
				goalStatus = gs.Params.Status
				goalOrigin = gs.Params.Origin
			}
		}
		if t := b.e.client(m.Method, m.Params.ThreadID, goalStatus, goalOrigin); t != nil && m.hasID() {
			// Only a new submission from the Desktop composer can supersede a
			// historical pause. Keep routing (including cancellation) independent
			// of the schema of the optional turn/start fields.
			var start struct {
				Params struct {
					TurnTrigger, ParentTurnID, RootTurnID string
					Input                                 json.RawMessage
				}
			}
			if json.Unmarshal(line, &start) == nil {
				p := start.Params
				t.composer = p.TurnTrigger == "composer" && p.ParentTurnID == "" && p.RootTurnID == ""
				// Automatic compaction can fail before a userMessage is persisted.
				t.userText = inputText(p.Input)
				t.hasInput = len(p.Input) > 0 && string(p.Input) != "[]" && string(p.Input) != "null"
			}
			b.desktop[string(m.ID)] = t
		}
	}
	_, err := b.toServer.Write(line)
	return err
}
func (b *bridge) tryAutoApprove(line []byte) (bool, error) {
	var raw struct {
		rpcHeader
		Params json.RawMessage
	}
	if json.Unmarshal(line, &raw) != nil || raw.Method == "" {
		return false, nil
	}
	if !raw.hasID() {
		if raw.Method == "serverRequest/resolved" && len(b.autoApproved) > 0 {
			var resolved struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(raw.Params, &resolved) == nil {
				key := string(bytes.TrimSpace(resolved.RequestID))
				if _, ok := b.autoApproved[key]; ok {
					delete(b.autoApproved, key)
					return true, nil
				}
			}
		}
		return false, nil
	}
	if b.autoApprove == nil || b.e.enabled() == "" || !b.autoApprove() {
		return false, nil
	}
	res, threadID, label, ok := autoApproveResponse(raw.Method, raw.Params)
	if !ok {
		return false, nil
	}
	reply, err := json.Marshal(map[string]any{"id": raw.ID, "result": res})
	if err != nil {
		return true, err
	}
	if _, err = b.toServer.Write(append(reply, '\n')); err != nil {
		return true, err
	}
	if b.autoApproved == nil {
		b.autoApproved = make(map[string]time.Time)
	}
	b.autoApproved[string(bytes.TrimSpace(raw.ID))] = time.Now()
	b.e.notice(threadID, "已自动批准"+label)
	b.e.server(raw.Method, params{ThreadID: threadID}, true)
	return true, nil
}
func (b *bridge) fromServer(line []byte) error {
	if handled, err := b.tryAutoApprove(line); handled || err != nil {
		return err
	}
	var m envelope
	if json.Unmarshal(line, &m) != nil {
		// Future interactive requests may also reuse notification field
		// names. Keep the conservative cancellation rule for those requests.
		var r routedRequest
		if json.Unmarshal(line, &r) == nil && r.Method != "" && r.hasID() {
			b.e.server(r.Method, params{ThreadID: r.Params.ThreadID}, true)
		}
	} else {
		if m.Method != "" {
			b.e.server(m.Method, m.Params, m.hasID())
		} else if m.hasID() {
			// Desktop 26.1209 goes straight to regular requests after a
			// successful initialize reply, without an initialized notification.
			if string(m.ID) == b.initializeID {
				b.initializeID = ""
				b.ready = m.ok() && string(m.Result) != "null"
			}
			var id string
			if json.Unmarshal(m.ID, &id) == nil && strings.HasPrefix(id, b.prefix) {
				p, ok := b.private[id]
				delete(b.private, id)
				if ok {
					if p.query != nil {
						p.query.reply <- m
					} else if m.ok() || !b.e.compactRefused(p.task, m.Error) {
						b.e.ack(p.task, m.ok(), m.Result)
					}
				}
				return nil
			}
			if t, ok := b.desktop[string(m.ID)]; ok {
				delete(b.desktop, string(m.ID))
				b.e.ack(t, m.ok(), m.Result)
			}
			if resumed, ok := b.threadOpens[string(m.ID)]; ok {
				delete(b.threadOpens, string(m.ID))
				var r openedThread
				if m.ok() && json.Unmarshal(m.Result, &r) == nil {
					b.e.rememberPolicy(r.Thread.ID, r.threadPolicy)
					if resumed != nil && b.e.tasks[r.Thread.ID] == resumed {
						// A successful resume is followed by a goal snapshot even
						// for ordinary conversations without a goal.
						resumed.expectResumeSync()
					}
				}
			}
		}
	}
	_, err := b.toUI.Write(line)
	return err
}
func (b *bridge) loop(hb func(int)) {
	defer b.cancel()
	defer b.toServer.Close()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	heartbeat := time.NewTicker(time.Second)
	defer heartbeat.Stop()
	for {
		// Prioritize a queued user action over any due recovery write.
		select {
		case line, open := <-b.client:
			if !open || b.fromDesktop(line) != nil {
				return
			}
			continue
		default:
		}
		select {
		case <-b.ctx.Done():
			return
		case line, open := <-b.client:
			if !open || b.fromDesktop(line) != nil {
				return
			}
		case line, open := <-b.server:
			if !open || b.fromServer(line) != nil {
				return
			}
		case q := <-b.queries:
			if q.ctx.Err() == nil {
				b.send(q.request, pending{query: q})
			}
		case v := <-b.checked:
			// Process pending user messages and notifications first. A stale ticket
			// is discarded even if the server replied to all three reads.
			for len(b.client) > 0 || len(b.server) > 0 {
				if len(b.client) > 0 {
					if b.fromDesktop(<-b.client) != nil {
						return
					}
				} else if b.fromServer(<-b.server) != nil {
					return
				}
			}
			b.e.checked(v.t, v.result)
		case event := <-b.rollouts:
			b.e.rollout(event)
		case now := <-tick.C:
			b.e.tick(now)
		case <-heartbeat.C:
			if b.ready {
				hb(len(b.e.tasks))
			}
			for key, p := range b.private {
				if p.query != nil && p.query.ctx.Err() != nil || p.task != nil && b.e.tasks[p.task.id] != p.task {
					delete(b.private, key)
				}
			}
			for key, t := range b.desktop {
				if b.e.tasks[t.id] != t {
					delete(b.desktop, key)
				}
			}
			for key, at := range b.autoApproved {
				if time.Since(at) > 2*time.Minute {
					delete(b.autoApproved, key)
				}
			}
		}
	}
}
func runBridge(cmd *exec.Cmd, home string, enabled func() string, autoApprove func() bool, notice func(string, string), hb func(int), retryDelay func(int) time.Duration, limitMode func() action) error {
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := &bridge{ctx: ctx, cancel: cancel, home: home, prefix: "watchdog-" + randomID() + "-", client: make(chan []byte, 8), server: make(chan []byte, 8), queries: make(chan *query), checked: make(chan verdict),
		rollouts: make(chan RolloutEvent), private: make(map[string]pending), desktop: make(map[string]*task), toServer: in, toUI: os.Stdout, autoApprove: autoApprove}
	b.e = engine{tasks: make(map[string]*task), retryDelay: retryDelay, limitMode: limitMode, enabled: enabled, notice: notice, check: b.startCheck, dispatch: func(t *task, r request) { b.send(r, pending{task: t}) }}
	go stream(ctx, os.Stdin, b.client)
	go stream(ctx, out, b.server)
	go observeBridgeRollouts(ctx, home, func(event RolloutEvent) {
		select {
		case b.rollouts <- event:
		case <-ctx.Done():
		}
	})
	b.loop(hb)
	// Desktop closed its pipe. Let the real server drain and exit on EOF.
	_, _ = io.Copy(io.Discard, out)
	return cmd.Wait()
}
func childCommand(exe string, args []string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000}
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		key = strings.ToUpper(key)
		if strings.HasPrefix(key, "WATCHDOG_") || key == "CODEX_CLI_PATH" || key == "CODEX_APP_RUNTIME_CLI_PATH" {
			continue
		}
		cmd.Env = append(cmd.Env, v)
	}
	cmd.Env = append(cmd.Env, "CODEX_APP_RUNTIME_CLI_PATH="+exe)
	return cmd
}
func serveStdio(args []string) bool {
	for i, v := range args {
		if v != "app-server" {
			continue
		}
		for _, arg := range args[i+1:] {
			if arg == "daemon" || arg == "proxy" || arg == "generate-ts" || arg == "generate-json-schema" || arg == "--listen" || strings.HasPrefix(arg, "--listen=") || strings.HasPrefix(arg, "--startup-") || arg == "--print-startup-config" || arg == "--help" {
				return false
			}
		}
		return true
	}
	return false
}
