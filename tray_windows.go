//go:build windows

// Adapted from sybxxx/codex-auto-retry, scripts/source/tray_windows.go.
// Copyright (c) 2026 sybxxx (TQY Local Tools), MIT license.
package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

type TrayOptions struct {
	Status         func() string
	Paused         func() bool
	SetPaused      func(bool)
	AutoApprove    func() bool
	SetAutoApprove func(bool)
	RetryMode      func() retryMode
	SetRetryMode   func(retryMode) error
	LimitMode      func() action
	SetLimitMode   func(action) error
	Exit           func()
	Open           func()
	Launch         func()
	StartupCommand string
	Notices        <-chan string
}

const (
	trayName           = "Codex Watchdog"
	trayRunKey         = `Software\Microsoft\Windows\CurrentVersion\Run`
	trayRunValue       = "CodexWatchdog"
	mfChecked          = 0x8
	menuStartup        = 1004
	menuLaunch         = 1005
	menuAutoApprove    = 1006
	menuRetryFixed     = 1007
	menuRetryBackoff   = 1008
	menuLimitCompact   = 1009
	menuLimitNewThread = 1010
	wmDestroy          = 0x0002
	wmTimer            = 0x0113
	wmClose            = 0x0010
	wmNull             = 0x0000
	wmLButtonDblClk    = 0x0203
	wmRButtonUp        = 0x0205
	wmAppTray          = 0x8001
	taskbarCreatedName = "TaskbarCreated"

	nimAdd     = 0
	nimModify  = 1
	nimDelete  = 2
	nifMessage = 0x1
	nifIcon    = 0x2
	nifTip     = 0x4
	nifInfo    = 0x10

	mfString       = 0x0000
	mfGrayed       = 0x0001
	mfSeparator    = 0x0800
	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100

	menuOpenStatus  = 1001
	menuTogglePause = 1002
	menuExit        = 1003
	trayTimerID     = 1
)

type trayPoint struct{ X, Y int32 }
type trayMessage struct {
	HWnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       trayPoint
	LPrivate uint32
}
type windowClass struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSmall  uintptr
}
type notifyIconData struct {
	Size             uint32
	HWnd             uintptr
	ID               uint32
	Flags            uint32
	CallbackMessage  uint32
	Icon             uintptr
	Tip              [128]uint16
	State            uint32
	StateMask        uint32
	Info             [256]uint16
	TimeoutOrVersion uint32
	InfoTitle        [64]uint16
	InfoFlags        uint32
	GUID             windows.GUID
	BalloonIcon      uintptr
}

var (
	trayUser32            = windows.NewLazySystemDLL("user32.dll")
	trayShell32           = windows.NewLazySystemDLL("shell32.dll")
	trayKernel32          = windows.NewLazySystemDLL("kernel32.dll")
	procRegisterClassEx   = trayUser32.NewProc("RegisterClassExW")
	procRegisterWindowMsg = trayUser32.NewProc("RegisterWindowMessageW")
	procCreateWindowEx    = trayUser32.NewProc("CreateWindowExW")
	procDefWindowProc     = trayUser32.NewProc("DefWindowProcW")
	procDestroyWindow     = trayUser32.NewProc("DestroyWindow")
	procPostMessage       = trayUser32.NewProc("PostMessageW")
	procGetMessage        = trayUser32.NewProc("GetMessageW")
	procTranslateMessage  = trayUser32.NewProc("TranslateMessage")
	procDispatchMessage   = trayUser32.NewProc("DispatchMessageW")
	procPostQuitMessage   = trayUser32.NewProc("PostQuitMessage")
	procSetTimer          = trayUser32.NewProc("SetTimer")
	procKillTimer         = trayUser32.NewProc("KillTimer")
	procLoadIcon          = trayUser32.NewProc("LoadIconW")
	procCreatePopupMenu   = trayUser32.NewProc("CreatePopupMenu")
	procAppendMenu        = trayUser32.NewProc("AppendMenuW")
	procCheckMenuRadio    = trayUser32.NewProc("CheckMenuRadioItem")
	procTrackPopupMenu    = trayUser32.NewProc("TrackPopupMenu")
	procDestroyMenu       = trayUser32.NewProc("DestroyMenu")
	procGetCursorPos      = trayUser32.NewProc("GetCursorPos")
	procSetForegroundWnd  = trayUser32.NewProc("SetForegroundWindow")
	procShellNotifyIcon   = trayShell32.NewProc("Shell_NotifyIconW")
	procGetModuleHandle   = trayKernel32.NewProc("GetModuleHandleW")
	trayWindowProc        = syscall.NewCallback(trayWndProc)
	trayApps              sync.Map
)

type trayApp struct {
	hwnd             uintptr
	taskbarCreated   uint32
	opts             TrayOptions
	lastTip          string
	installed        bool
	icon, pausedIcon uintptr
}

func runTray(opts TrayOptions) error {
	if opts.Status == nil || opts.Paused == nil || opts.SetPaused == nil || opts.Exit == nil || opts.Open == nil {
		return errors.New("incomplete tray options")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	taskbarCreated, err := registerTaskbarCreatedMessage()
	if err != nil {
		return err
	}
	className, _ := windows.UTF16PtrFromString(fmt.Sprintf("CodexWatchdogTray-%d", os.Getpid()))
	instance, _, _ := procGetModuleHandle.Call(0)
	icon, _, _ := procLoadIcon.Call(0, 32512)
	wc := windowClass{Size: uint32(unsafe.Sizeof(windowClass{})), WndProc: trayWindowProc, Instance: instance, Icon: icon, IconSmall: icon, ClassName: className}
	if result, _, err := procRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); result == 0 {
		return fmt.Errorf("register tray window: %w", err)
	}
	// Keep the owner hidden and out of Alt+Tab, but allow menu activation.
	const wsExToolWindow, wsPopup = 0x80, 0x80000000
	hwnd, _, err := procCreateWindowEx.Call(wsExToolWindow, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(className)), wsPopup, 0, 0, 0, 0, 0, 0, instance, 0)
	if hwnd == 0 {
		return fmt.Errorf("create tray window: %w", err)
	}

	app := &trayApp{hwnd: hwnd, taskbarCreated: taskbarCreated, opts: opts,
		icon: loadSharedIcon(32516), pausedIcon: loadSharedIcon(32515)}
	trayApps.Store(hwnd, app)
	defer trayApps.Delete(hwnd)
	if timer, _, callErr := procSetTimer.Call(hwnd, trayTimerID, 1000, 0); timer == 0 {
		procDestroyWindow.Call(hwnd)
		return fmt.Errorf("start tray timer: %w", callErr)
	}
	// Explorer may start after us on sign-in. Retry registration on each tick.
	app.refresh()
	var message trayMessage
	for {
		result, _, callErr := procGetMessage.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
		switch int32(result) {
		case -1:
			procDestroyWindow.Call(hwnd)
			return fmt.Errorf("read tray messages: %w", callErr)
		case 0:
			return nil
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&message)))
		procDispatchMessage.Call(uintptr(unsafe.Pointer(&message)))
	}
}

func trayWndProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	value, ok := trayApps.Load(hwnd)
	if !ok {
		result, _, _ := procDefWindowProc.Call(hwnd, uintptr(message), wParam, lParam)
		return result
	}
	app := value.(*trayApp)
	if app.taskbarCreated != 0 && message == app.taskbarCreated {
		// A DPI change can produce this broadcast even if Explorer still has
		// our old icon. Delete that copy before trying NIM_ADD again.
		app.removeIcon()
		app.installed = false
		app.refresh()
		return 0
	}
	switch message {
	case wmTimer:
		app.refresh()
		return 0
	case wmAppTray:
		switch uint32(lParam) {
		case wmLButtonDblClk:
			app.opts.Open()
		case wmRButtonUp:
			app.showMenu()
		}
		return 0
	case wmClose:
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procKillTimer.Call(hwnd, trayTimerID)
		app.removeIcon()
		app.opts.Exit()
		procPostQuitMessage.Call(0)
		return 0
	}
	result, _, _ := procDefWindowProc.Call(hwnd, uintptr(message), wParam, lParam)
	return result
}

func registerTaskbarCreatedMessage() (uint32, error) {
	name, err := windows.UTF16PtrFromString(taskbarCreatedName)
	if err != nil {
		return 0, fmt.Errorf("encode %s message name: %w", taskbarCreatedName, err)
	}
	result, _, callErr := procRegisterWindowMsg.Call(uintptr(unsafe.Pointer(name)))
	if result == 0 {
		if callErr == nil {
			callErr = windows.GetLastError()
		}
		return 0, fmt.Errorf("register %s message: %w", taskbarCreatedName, callErr)
	}
	return uint32(result), nil
}

func (a *trayApp) removeIcon() {
	data := notifyIconData{Size: uint32(unsafe.Sizeof(notifyIconData{})), HWnd: a.hwnd, ID: 1}
	procShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&data)))
}

func loadSharedIcon(resourceID uintptr) uintptr {
	icon, _, _ := procLoadIcon.Call(0, resourceID)
	return icon
}

func (a *trayApp) notify(title, text string) {
	data := notifyIconData{Size: uint32(unsafe.Sizeof(notifyIconData{})), HWnd: a.hwnd, ID: 1, Flags: nifInfo, InfoFlags: 0x1 | 0x80}
	copyUTF16(data.InfoTitle[:], title)
	copyUTF16(data.Info[:], text)
	procShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&data)))
}

func appendTrayMenu(menu uintptr, flags uint32, id uint16, label string) {
	var ptr *uint16
	if label != "" {
		ptr, _ = windows.UTF16PtrFromString(label)
	}
	procAppendMenu.Call(menu, uintptr(flags), uintptr(id), uintptr(unsafe.Pointer(ptr)))
}

func (a *trayApp) refresh() {
	icon, status := a.icon, a.opts.Status()
	if a.opts.Paused() {
		icon, status = a.pausedIcon, "监控已暂停"
	} else if a.opts.AutoApprove != nil && a.opts.AutoApprove() {
		status += " · 自动审批"
	}
	tip := trayName + " · " + status
	if !a.installed || a.lastTip != tip {
		data := notifyIconData{Size: uint32(unsafe.Sizeof(notifyIconData{})), HWnd: a.hwnd, ID: 1, Flags: nifMessage | nifIcon | nifTip, CallbackMessage: wmAppTray, Icon: icon}
		copyUTF16(data.Tip[:], tip)
		op := uintptr(nimAdd)
		if a.installed {
			op = nimModify
		}
		result, _, _ := procShellNotifyIcon.Call(op, uintptr(unsafe.Pointer(&data)))
		a.installed = result != 0
		if !a.installed {
			return
		}
		a.lastTip = tip
	}
	// Drain at most one notice per tick to avoid delaying UI commands.
	select {
	case notice, ok := <-a.opts.Notices:
		if !ok {
			a.opts.Notices = nil
		} else if notice != "" {
			a.notify(trayName, notice)
		}
	default:
	}
}

func (a *trayApp) appendRecoveryMenu(menu uintptr) {
	appendTrayMenu(menu, mfSeparator, 0, "")
	if a.opts.RetryMode != nil && a.opts.SetRetryMode != nil {
		appendTrayMenu(menu, mfString, menuRetryFixed, "固定重试（每 5 秒，无限次）")
		appendTrayMenu(menu, mfString, menuRetryBackoff, "退避重试（5、10、30 秒各 2 次，之后每分钟）")
		selected := uintptr(menuRetryFixed)
		if a.opts.RetryMode() == retryBackoff {
			selected = menuRetryBackoff
		}
		procCheckMenuRadio.Call(menu, menuRetryFixed, menuRetryBackoff, selected, 0)
		appendTrayMenu(menu, mfSeparator, 0, "")
	}
	if a.opts.LimitMode != nil && a.opts.SetLimitMode != nil {
		appendTrayMenu(menu, mfString, menuLimitCompact, "轮数或上下文超限时压缩")
		appendTrayMenu(menu, mfString, menuLimitNewThread, "轮数或上下文超限时开新对话")
		selected := uintptr(menuLimitCompact)
		if a.opts.LimitMode() == newThread {
			selected = menuLimitNewThread
		}
		procCheckMenuRadio.Call(menu, menuLimitCompact, menuLimitNewThread, selected, 0)
		appendTrayMenu(menu, mfSeparator, 0, "")
	}
}

func (a *trayApp) selectLimitMode(command uintptr) {
	mode := compact
	if command == menuLimitNewThread {
		mode = newThread
	}
	if a.opts.LimitMode() != mode && a.opts.SetLimitMode(mode) != nil {
		a.notify(trayName, "无法保存超限处理方式，请检查状态目录的写入权限。")
	}
}

func (a *trayApp) showMenu() {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)
	appendTrayMenu(menu, mfGrayed, 0, strings.ReplaceAll(a.lastTip, "&", "&&"))
	appendTrayMenu(menu, mfSeparator, 0, "")
	if a.opts.Launch != nil {
		appendTrayMenu(menu, mfString, menuLaunch, "启动受监控的 Codex")
	}
	pauseText := "暂停监控"
	if a.opts.Paused() {
		pauseText = "恢复监控"
	}
	appendTrayMenu(menu, mfString, menuTogglePause, pauseText)
	if a.opts.AutoApprove != nil && a.opts.SetAutoApprove != nil {
		approveFlags := uint32(mfString)
		if a.opts.AutoApprove() {
			approveFlags |= mfChecked
		}
		appendTrayMenu(menu, approveFlags, menuAutoApprove, "自动批准审批")
	}
	a.appendRecoveryMenu(menu)
	enabled, err := trayStartupEnabled(a.opts.StartupCommand)
	flags := uint32(mfString)
	if enabled {
		flags |= mfChecked
	}
	label := "开机自启（当前用户登录时）"
	if err != nil {
		flags |= mfGrayed
		label = "开机自启（无法读取或已有其他路径）"
	}
	appendTrayMenu(menu, flags, menuStartup, label)
	appendTrayMenu(menu, mfString, menuOpenStatus, "打开状态目录")
	appendTrayMenu(menu, mfSeparator, 0, "")
	appendTrayMenu(menu, mfString, menuExit, "退出监控")
	var point trayPoint
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&point)))
	// Explorer's notification area (including the overflow flyout) owns focus.
	// TrackPopupMenu needs our window in the foreground for outside clicks to
	// dismiss it. Post WM_NULL immediately afterwards so it can reopen reliably.
	procSetForegroundWnd.Call(a.hwnd)
	command, _, _ := procTrackPopupMenu.Call(menu, tpmRightButton|tpmReturnCmd, uintptr(point.X), uintptr(point.Y), 0, a.hwnd, 0)
	procPostMessage.Call(a.hwnd, wmNull, 0, 0)
	switch command {
	case menuLaunch:
		if a.opts.Launch != nil {
			a.opts.Launch()
		}
	case menuOpenStatus:
		a.opts.Open()
	case menuTogglePause:
		a.opts.SetPaused(!a.opts.Paused())
		a.refresh()
	case menuAutoApprove:
		if a.opts.AutoApprove != nil && a.opts.SetAutoApprove != nil {
			a.opts.SetAutoApprove(!a.opts.AutoApprove())
			a.refresh()
		}
	case menuRetryFixed, menuRetryBackoff:
		mode := retryFixed
		if command == menuRetryBackoff {
			mode = retryBackoff
		}
		if a.opts.RetryMode() != mode && a.opts.SetRetryMode(mode) != nil {
			a.notify(trayName, "无法保存重试策略，请检查状态目录的写入权限。")
		}
	case menuLimitCompact, menuLimitNewThread:
		a.selectLimitMode(command)
	case menuStartup:
		if err != nil || traySetStartup(a.opts.StartupCommand, !enabled) != nil {
			a.notify(trayName, "无法更新开机自启，请检查当前用户的启动项。")
		} else if enabled {
			a.notify(trayName, "已关闭开机自启。")
		} else {
			a.notify(trayName, "当前用户下次登录 Windows 时将自动启动监控。")
		}
	case menuExit:
		procPostMessage.Call(a.hwnd, wmClose, 0, 0)
	}
}

func trayStartupEnabled(command string) (bool, error) {
	if strings.TrimSpace(command) == "" {
		return false, errors.New("empty startup command")
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, trayRunKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer key.Close()
	return trayOwnsStartup(key, command)
}

type trayValueReader interface {
	GetStringValue(name string) (val string, valtype uint32, err error)
}

func trayOwnsStartup(key trayValueReader, command string) (bool, error) {
	existing, _, err := key.GetStringValue(trayRunValue)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if existing != command {
		return false, errors.New("startup value belongs to another installation")
	}
	return true, nil
}

func traySetStartup(command string, enable bool) error {
	encoded, err := windows.UTF16FromString(command)
	if err != nil || strings.TrimSpace(command) == "" || len(encoded) > 261 {
		return errors.New("invalid startup command")
	}
	key, _, err := registry.CreateKey(registry.CURRENT_USER, trayRunKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	present, err := trayOwnsStartup(key, command)
	if err != nil || present == enable {
		return err
	}
	if enable {
		return key.SetStringValue(trayRunValue, command)
	}
	return key.DeleteValue(trayRunValue)
}

func copyUTF16(destination []uint16, value string) {
	if len(destination) == 0 {
		return
	}
	encoded, _ := windows.UTF16FromString(strings.ReplaceAll(value, "\x00", " "))
	n := copy(destination[:len(destination)-1], encoded)
	if n > 0 && destination[n-1] >= 0xd800 && destination[n-1] <= 0xdbff {
		n--
	}
	destination[n] = 0
}
