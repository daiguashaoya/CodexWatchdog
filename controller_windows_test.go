//go:build windows

package main

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func TestMonitorPauseAndTimer(t *testing.T) {
	m := monitorPulse{dir: t.TempDir()}
	m.setPaused(false)
	previous := trayEpoch(m.dir)
	if previous == "" || m.paused() {
		t.Fatal("missing initial monitor heartbeat")
	}
	for range 8 {
		start := make(chan struct{})
		var writers sync.WaitGroup
		for range 3 {
			writers.Add(1)
			go func() {
				defer writers.Done()
				<-start
				m.pulse()
			}()
		}
		close(start)
		m.setPaused(true)
		writers.Wait()
		if !m.paused() || trayEpoch(m.dir) != "" {
			t.Fatal("timer restored a heartbeat after pause")
		}
		m.setPaused(false)
		next := trayEpoch(m.dir)
		if m.paused() || next == "" || next == previous {
			t.Fatal("resuming did not invalidate the previous generation")
		}
		previous = next
	}
}

func TestMonitorPauseWhenReplacementFails(t *testing.T) {
	m := monitorPulse{dir: t.TempDir()}
	m.setPaused(false)
	if trayEpoch(m.dir) == "" {
		t.Fatal("missing initial monitor heartbeat")
	}
	// A directory in place of the staged file makes the atomic write fail.
	blocked := stateFile(m.dir, fmt.Sprintf("monitor.%d.tmp", os.Getpid()))
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	m.setPaused(true)
	if !m.paused() || trayEpoch(m.dir) != "" {
		t.Fatal("failed write left the previous monitor active")
	}
}

func TestMonitorReadDuringRefresh(t *testing.T) {
	dir := t.TempDir()
	m := monitorPulse{dir: dir, epoch: randomID()}
	m.pulse()
	epoch := m.epoch
	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 2 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				if got := trayEpoch(dir); got != epoch {
					t.Error("lost a live monitor while publishing an unchanged heartbeat")
					return
				}
			}
		}()
	}
	for range 80 {
		m.pulse()
	}
	close(done)
	readers.Wait()
}

func TestAutoApproveControlFile(t *testing.T) {
	dir := t.TempDir()
	if !autoApproveEnabled(dir) {
		t.Fatal("auto-approve should default to enabled")
	}
	setAutoApprove(dir, false)
	if autoApproveEnabled(dir) {
		t.Fatal("auto-approve should be disabled after setAutoApprove(false)")
	}
	setAutoApprove(dir, true)
	if !autoApproveEnabled(dir) {
		t.Fatal("auto-approve should be enabled after setAutoApprove(true)")
	}
}

func TestRetryModeControlFile(t *testing.T) {
	dir := t.TempDir()
	tray, bridge := retryModeReader(dir), retryModeReader(dir)
	if tray() != retryBackoff || bridge() != retryBackoff {
		t.Fatal("a new installation should use backoff retries")
	}
	for _, mode := range []retryMode{retryBackoff, retryFixed} {
		if err := setRetryMode(dir, mode); err != nil {
			t.Fatal(err)
		}
		restarted := retryModeReader(dir)
		if tray() != mode || bridge() != mode || restarted() != mode {
			t.Fatalf("mode %s not applied to existing and new readers", mode)
		}
	}
	if err := put(dir, "retry-mode", "unknown"); err != nil || bridge() != retryBackoff {
		t.Fatal("malformed preference must default to backoff retries")
	}
	if err := setRetryMode(dir, retryFixed); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(stateFile(dir, fmt.Sprintf("retry-mode.%d.tmp", os.Getpid())), 0700); err != nil {
		t.Fatal(err)
	}
	if err := setRetryMode(dir, retryBackoff); err == nil || tray() != retryFixed || bridge() != retryFixed {
		t.Fatal("failed write reported success or changed active strategy")
	}
}

func TestLiveRetryModeChange(t *testing.T) {
	dir := t.TempDir()
	if err := setRetryMode(dir, retryFixed); err != nil {
		t.Fatal(err)
	}
	mode := retryModeReader(dir)
	b, _, _ := wireBridge(t)
	e := &b.e
	e.retryDelay = func(attempts int) time.Duration { return mode().delay(attempts) }
	checks := 0
	e.check = func(*task) { checks++ }
	fail := func(id string, attempts int) *task {
		cur := &task{id: id, phase: running, epoch: "live", attempts: attempts}
		e.tasks[id] = cur
		e.finish(cur, turn{Status: "failed", Error: &failure{Message: "HTTP 503"}})
		return cur
	}
	old, fresh := fail(rollID, 6), fail(rollTurn, 0)
	e.tick(old.failedAt.Add(4900 * time.Millisecond))
	if err := setRetryMode(dir, retryBackoff); err != nil {
		t.Fatal(err)
	}
	// A switch just before the old deadline must be observed even between polls.
	e.tick(fresh.due)
	if old.phase != waiting || old.due.Sub(old.failedAt) != time.Minute || fresh.phase != checking || checks != 1 {
		t.Fatal("switching strategies did not respect the two independent attempt counts")
	}
	if err := setRetryMode(dir, retryFixed); err != nil {
		t.Fatal(err)
	}
	e.tick(old.failedAt.Add(7 * time.Second))
	if old.phase != checking || checks != 2 {
		t.Fatal("time already waited was lost or preflight was duplicated")
	}
	e.enabled = func() string { return "" }
	e.checked(old, checkResult{})
	e.tick(time.Now().Add(time.Hour))
	if len(e.tasks) != 0 || checks != 2 {
		t.Fatal("pause did not invalidate pending retries")
	}
}
