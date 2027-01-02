//go:build windows

// Includes TaskbarCreated registration test adapted from sybxxx/codex-auto-retry (MIT).
package main

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func TestRegisterTaskbarCreatedMessage(t *testing.T) {
	first, err := registerTaskbarCreatedMessage()
	if err != nil || first == 0 {
		t.Fatalf("TaskbarCreated message registration failed: id=%d err=%v", first, err)
	}
	second, err := registerTaskbarCreatedMessage()
	if err != nil || second != first {
		t.Fatalf("TaskbarCreated message registration was not stable: first=%d second=%d err=%v", first, second, err)
	}
}

func TestTrayNotificationUTF16(t *testing.T) {
	for _, tc := range []struct {
		size       int
		text, want string
	}{
		{0, "X", ""}, {1, "X", ""}, {3, "中😀文", "中"}, {4, "中😀文", "中😀"}, {8, "a\x00b", "a b"},
	} {
		buf := make([]uint16, tc.size)
		copyUTF16(buf, tc.text)
		if got := windows.UTF16ToString(buf); got != tc.want {
			t.Errorf("converted %q at %d units to %q, want %q", tc.text, tc.size, got, tc.want)
		}
	}
}

type testStartupKey struct {
	value string
	err   error
}

func (k testStartupKey) GetStringValue(name string) (string, uint32, error) {
	if name != trayRunValue {
		return "", 0, errors.New("unexpected registry name")
	}
	return k.value, registry.SZ, k.err
}

func TestStartupValueOwnership(t *testing.T) {
	for _, tc := range []struct {
		key              testStartupKey
		enabled, wantErr bool
	}{
		{testStartupKey{"watchdog tray", nil}, true, false},
		{testStartupKey{"", registry.ErrNotExist}, false, false},
		{testStartupKey{"other application", nil}, false, true},
		{testStartupKey{"", windows.ERROR_ACCESS_DENIED}, false, true},
	} {
		enabled, err := trayOwnsStartup(tc.key, "watchdog tray")
		if enabled != tc.enabled || (err != nil) != tc.wantErr {
			t.Fatalf("unexpected startup state: %t %v", enabled, err)
		}
	}
}

// Run only on an interactive desktop. The hidden test window registers its own
// icon, simulates an Explorer restart, exercises its callback and exits. No
// real processes are stopped, files opened or registry values written.
func TestTraySmoke(t *testing.T) {
	if os.Getenv("WATCHDOG_TRAY_SMOKE") != "1" {
		t.Skip("set WATCHDOG_TRAY_SMOKE=1 to test the local notification area")
	}
	var refreshed, opened, exited int
	registered := false
	opts := TrayOptions{
		Status: func() string { refreshed++; return "托盘自检" },
		Paused: func() bool { return false }, SetPaused: func(bool) {},
		Exit: func() { exited++ },
		Open: func() {
			opened++
			trayApps.Range(func(_, value any) bool {
				registered = value.(*trayApp).installed
				return false
			})
		},
	}
	go func() {
		for {
			found := false
			trayApps.Range(func(key, value any) bool {
				a := value.(*trayApp)
				procPostMessage.Call(a.hwnd, uintptr(a.taskbarCreated), 0, 0)
				procPostMessage.Call(a.hwnd, wmAppTray, 1, wmLButtonDblClk)
				procPostMessage.Call(a.hwnd, wmClose, 0, 0)
				found = true
				return false
			})
			if found {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	if err := runTray(opts); err != nil {
		t.Fatal(err)
	}
	if refreshed < 2 || opened != 1 || exited != 1 || !registered {
		t.Fatalf("unexpected tray state: refresh=%d open=%d exit=%d registered=%t", refreshed, opened, exited, registered)
	}
}

// Build a real Win32 menu without showing a window or touching the live tray.
func TestRecoveryMenu(t *testing.T) {
	dir := t.TempDir()
	bridgeMode := limitModeReader(dir)
	app := trayApp{opts: TrayOptions{
		RetryMode: retryModeReader(dir), SetRetryMode: func(mode retryMode) error { return setRetryMode(dir, mode) },
		LimitMode: limitModeReader(dir), SetLimitMode: func(mode action) error { return setLimitMode(dir, mode) },
	}}
	getState := trayUser32.NewProc("GetMenuState")
	check := func(retryID, limitID uintptr, want action) {
		t.Helper()
		menu, _, _ := procCreatePopupMenu.Call()
		if menu == 0 {
			t.Fatal("could not create popup")
		}
		defer procDestroyMenu.Call(menu)
		app.appendRecoveryMenu(menu)
		for _, id := range []uintptr{menuRetryFixed, menuRetryBackoff, menuLimitCompact, menuLimitNewThread} {
			state, _, _ := getState.Call(menu, id, 0)
			if uint32(state) == 0xffffffff || (state&mfChecked != 0) != (id == retryID || id == limitID) {
				t.Fatalf("missing or incorrect check state for item %d: %x", id, state)
			}
		}
		if bridgeMode() != want || limitModeReader(dir)() != want {
			t.Fatal("existing and restarted bridges must agree with tray")
		}
	}
	check(menuRetryBackoff, menuLimitCompact, compact)
	app.selectLimitMode(menuLimitNewThread)
	check(menuRetryBackoff, menuLimitNewThread, newThread)
	if err := setRetryMode(dir, retryFixed); err != nil {
		t.Fatal(err)
	}
	check(menuRetryFixed, menuLimitNewThread, newThread)
	app.selectLimitMode(menuLimitCompact)
	check(menuRetryFixed, menuLimitCompact, compact)
	if err := put(dir, "limit-mode", "invalid"); err != nil {
		t.Fatal(err)
	}
	check(menuRetryFixed, menuLimitCompact, compact)
}

// This dedicated test process is driven by tests/tray_menu.ps1 via Explorer.
// It never launches Codex, changes startup settings or touches the live tray.
func TestTrayMenuFixture(t *testing.T) {
	if os.Getenv("WATCHDOG_TRAY_MENU") != "1" {
		t.Skip("run tests/tray_menu.ps1 on an interactive desktop")
	}
	label := fmt.Sprintf("WD-Tray-%d", os.Getpid())
	dir := t.TempDir()
	var changes []retryMode
	var limits []action
	if err := runTray(TrayOptions{
		Status:    func() string { return label },
		Paused:    func() bool { return false },
		SetPaused: func(bool) { t.Error("outside click selected Pause") },
		RetryMode: retryModeReader(dir),
		SetRetryMode: func(mode retryMode) error {
			changes = append(changes, mode)
			return setRetryMode(dir, mode)
		},
		LimitMode: limitModeReader(dir),
		SetLimitMode: func(mode action) error {
			limits = append(limits, mode)
			return setLimitMode(dir, mode)
		},
		Open: func() { t.Error("outside click selected Open") },
		Exit: func() {},
	}); err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0] != retryFixed || changes[1] != retryBackoff || retryModeReader(dir)() != retryBackoff {
		t.Fatalf("unexpected retry mode changes: %v", changes)
	}
	if len(limits) != 2 || limits[0] != newThread || limits[1] != compact || limitModeReader(dir)() != compact {
		t.Fatalf("unexpected limit mode changes: %v", limits)
	}
}
