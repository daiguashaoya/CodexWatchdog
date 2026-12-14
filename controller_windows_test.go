//go:build windows

package main

import (
	"fmt"
	"os"
	"sync"
	"testing"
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
