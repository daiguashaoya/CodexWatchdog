package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Control files contain only a fresh run ID / a count. Exiting the tray
// invalidates pending timers but never closes the Desktop's transport.
func stateFile(dir, name string) string { return filepath.Join(dir, name) }
func put(dir, name, data string) error {
	dest := stateFile(dir, name)
	tmp := fmt.Sprintf("%s.%d.tmp", dest, os.Getpid())
	if err := os.WriteFile(tmp, []byte(data), 0600); err != nil {
		return err
	}
	// On Windows a reader can briefly hold the destination without delete
	// sharing. Retry the atomic replacement, never publish a partial epoch.
	for i := 0; ; i++ {
		err := os.Rename(tmp, dest)
		if i == 4 || (!errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION)) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}
func fresh(path string) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	age := time.Since(st.ModTime())
	return age >= -time.Second && age < 5*time.Second
}
func trayEpoch(dir string) string {
	p := stateFile(dir, "monitor")
	// Refresh can briefly collide with a Windows file open. Reopen the
	// current path on a transient error, never reuse a cached epoch.
	for i := 0; i < 4; i++ {
		value, err := readEpoch(p)
		if err == nil {
			return value
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !os.IsNotExist(err) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	return ""
}

func readEpoch(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	// Allow the tray to replace the file while a reader holds it. Get age
	// and contents from the same file so two generations cannot be mixed.
	h, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() != 32 {
		return "", err
	}
	age := time.Since(st.ModTime())
	if age < -time.Second || age >= 5*time.Second {
		return "", nil
	}
	var buf [32]byte
	if _, err := io.ReadFull(f, buf[:]); err != nil {
		return "", err
	}
	return string(buf[:]), nil
}

// Serialize the timer and tray callbacks through publication. A pulse that
// started before Pause must never put the old epoch back after Pause returns.
type monitorPulse struct {
	mu         sync.Mutex
	dir, epoch string
}

func (m *monitorPulse) paused() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.epoch == ""
}

func (m *monitorPulse) setPaused(paused bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.epoch = ""
	if !paused {
		m.epoch = randomID()
	}
	m.publishLocked()
}

func (m *monitorPulse) pulse() {
	m.mu.Lock()
	defer m.mu.Unlock()
	// A normal heartbeat only changes the timestamp. Replacing the file
	// every second can conflict with reads on Windows, losing live tasks.
	// Only refresh our own epoch. Changes (including pause/resume) still
	// publish a new value atomically.
	path := stateFile(m.dir, "monitor")
	if b, err := os.ReadFile(path); err == nil && string(b) == m.epoch {
		now := time.Now()
		if m.epoch == "" || os.Chtimes(path, now, now) == nil {
			return
		}
	}
	m.publishLocked()
}

func (m *monitorPulse) publishLocked() {
	if err := put(m.dir, "monitor", m.epoch); err != nil && m.epoch == "" {
		// A failed replacement must not leave the previous heartbeat active.
		path := stateFile(m.dir, "monitor")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			_ = os.Truncate(path, 0)
		}
	}
}

func writePulse(dir string, n int, sessions []string) {
	_ = put(dir, fmt.Sprintf("bridge-%d", os.Getpid()), fmt.Sprint(n))
	_ = put(dir, fmt.Sprintf("bridge-%d-sessions", os.Getpid()), strings.Join(sessions, "\n"))
}

func bridgeOwnsThread(dir, thread string) bool {
	if thread == "" {
		return false
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "bridge-*-sessions"))
	for _, path := range matches {
		if !fresh(path) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, id := range strings.Fields(string(data)) {
			if strings.EqualFold(id, thread) {
				return true
			}
		}
	}
	return false
}
func autoApproveEnabled(dir string) bool {
	p := stateFile(dir, "auto-approve")
	for i := 0; i < 4; i++ {
		b, err := os.ReadFile(p)
		if err == nil {
			return strings.TrimSpace(string(b)) != "0"
		}
		if os.IsNotExist(err) {
			return true
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	return true
}
func setAutoApprove(dir string, enabled bool) {
	val := "0"
	if enabled {
		val = "1"
	}
	_ = put(dir, "auto-approve", val)
}

func wrapperEnvironmentEnabled(self string) bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	command, _, err := key.GetStringValue("CODEX_CLI_PATH")
	if err != nil || !strings.EqualFold(strings.Trim(strings.TrimSpace(command), `"`), self) {
		return false
	}
	real, _, err := key.GetStringValue("WATCHDOG_CODEX_EXE")
	return err == nil && filepath.IsAbs(real) && strings.EqualFold(filepath.Base(real), "codex.exe")
}

func setWrapperEnvironment(self string, enabled bool) error {
	ps := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	script := filepath.Join(filepath.Dir(self), "Launch.ps1")
	args := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script}
	if enabled {
		args = append(args, "-ConfigureWrapper")
	} else {
		args = append(args, "-DisableWrapper")
	}
	cmd := exec.Command(ps, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Run()
}
func status(dir string) (string, bool) {
	matches, _ := filepath.Glob(filepath.Join(dir, "bridge-*"))
	total, n := 0, 0
	for _, p := range matches {
		name := strings.TrimPrefix(filepath.Base(p), "bridge-")
		if name == filepath.Base(p) || name == "" || strings.Trim(name, "0123456789") != "" || !fresh(p) {
			continue
		}
		b, err := os.ReadFile(p)
		var k int
		if err == nil {
			if _, err = fmt.Sscan(string(b), &k); err == nil {
				n++
				total += k
			}
		}
	}
	if n == 0 {
		return "仅日志提醒 · 等待受监控的 Codex", false
	}
	return fmt.Sprintf("已连接 · 正在跟踪 %d 个任务", total), true
}

type logEntry struct{ Time, Session, Message string }

func record(dir, id, msg string) {
	if len(id) > 8 {
		id = id[len(id)-8:]
	}
	data, _ := json.Marshal(logEntry{time.Now().Format(time.RFC3339), id, msg})
	path := stateFile(dir, "events.jsonl")
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err == nil {
		_, _ = f.Write(append(data, '\n'))
		_ = f.Close()
	}
}
func logSize(dir string) int64 {
	if fi, err := os.Stat(stateFile(dir, "events.jsonl")); err == nil {
		return fi.Size()
	}
	return 0
}
func tail(dir string, offset int64, notify chan<- string) int64 {
	f, err := os.Open(stateFile(dir, "events.jsonl"))
	if err != nil {
		return offset
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() < offset {
		offset = 0
	}
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return offset
	}
	r := bufio.NewReader(f)
	for {
		raw, err := r.ReadBytes('\n')
		if err != nil {
			return offset
		}
		offset += int64(len(raw))
		var l logEntry
		if json.Unmarshal(raw, &l) == nil {
			if l.Session != "" {
				l.Message = "会话 " + l.Session + " · " + l.Message
			}
			select {
			case notify <- l.Message:
			default:
			}
		}
	}
}
func launch(self, dir string) {
	ps := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.Command(ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", filepath.Join(filepath.Dir(self), "Launch.ps1"))
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 10 {
			record(dir, "", "Codex 已运行，保留现有任务。请在方便时完全退出，再从托盘启动。")
			return
		}
		record(dir, "", "启动失败。请检查 Desktop 安装和 Launch.ps1。")
		return
	}
	for i := 0; i < 35; i++ {
		time.Sleep(time.Second)
		if _, ok := status(dir); ok {
			record(dir, "", "已连接 Desktop，自动恢复可用")
			return
		}
	}
	record(dir, "", "尚未收到 App Server 心跳，目前仅日志提醒。")
}
func controller(self, dir, home string, open bool) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	name, _ := windows.UTF16PtrFromString("Local\\CodexWatchdog.Controller.v1")
	handle, err := windows.CreateMutex(nil, false, name)
	if handle != 0 {
		defer windows.CloseHandle(handle)
	}
	if err == windows.ERROR_ALREADY_EXISTS {
		if open {
			if _, ok := status(dir); !ok {
				launch(self, dir)
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var launching atomic.Bool
	monitor := monitorPulse{dir: dir, epoch: randomID()}
	monitor.pulse()
	notify := make(chan string, 32)
	offset := logSize(dir)
	var done = make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		i := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				i++
				if i%2 == 0 {
					monitor.pulse()
				}
				offset = tail(dir, offset, notify)
			}
		}
	}()
	defer func() { cancel(); <-done; _ = os.Remove(stateFile(dir, "monitor")) }()
	go observeRollouts(ctx, home, func(ev RolloutEvent) {
		if monitor.paused() {
			return
		}
		if bridgeOwnsThread(dir, ev.ThreadID) {
			return
		}
		if classify(&failure{Message: ev.ErrorText}) != nothing {
			record(dir, ev.ThreadID, "检测到 Codex 实例失败。当前仅提醒，无法接管已有实例的通信。")
		}
	})
	start := func() {
		if _, ok := status(dir); ok {
			record(dir, "", "受监控的 Desktop 已连接")
			return
		}
		if launching.CompareAndSwap(false, true) {
			go func() { defer launching.Store(false); launch(self, dir) }()
		}
	}
	var autoApprove atomic.Bool
	autoApprove.Store(autoApproveEnabled(dir))
	if open {
		start()
	}
	return runTray(TrayOptions{Status: func() string { s, _ := status(dir); return s }, Paused: monitor.paused,
		SetPaused:   monitor.setPaused,
		AutoApprove: autoApprove.Load,
		SetAutoApprove: func(v bool) {
			autoApprove.Store(v)
			setAutoApprove(dir, v)
			if v {
				record(dir, "", "已开启自动批准审批")
			} else {
				record(dir, "", "已关闭自动批准审批")
			}
		},
		Exit: cancel, Launch: start, Open: func() { _ = exec.Command(filepath.Join(os.Getenv("SystemRoot"), "explorer.exe"), dir).Start() },
		WrapperEnabled: func() bool { return wrapperEnvironmentEnabled(self) },
		SetWrapper:     func(enabled bool) error { return setWrapperEnvironment(self, enabled) },
		StartupCommand: "\"" + self + "\" tray", Notices: notify})
}
