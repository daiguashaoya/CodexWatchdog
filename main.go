//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	self, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	args := os.Args[1:]
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		home = filepath.Join(os.Getenv("USERPROFILE"), ".codex")
	}
	dir := filepath.Join(os.Getenv("LOCALAPPDATA"), "CodexWatchdog")
	if os.Getenv("WATCHDOG_STATE") != "" {
		dir = os.Getenv("WATCHDOG_STATE")
	}
	real := os.Getenv("WATCHDOG_CODEX_EXE")
	// Cockpit and other Codex launchers may provide the bundled CLI through
	// the runtime path instead of the Watchdog-specific variable. Accepting it
	// keeps the same wrapper usable without changing the Desktop environment.
	if real == "" {
		real = os.Getenv("CODEX_APP_RUNTIME_CLI_PATH")
	}
	if real == "" && (len(args) == 0 || args[0] == "tray" || args[0] == "launch") {
		if err := controller(self, dir, home, len(args) == 0 || args[0] == "launch"); err != nil {
			os.Exit(1)
		}
		return
	}
	if !filepath.IsAbs(real) || !strings.EqualFold(filepath.Base(real), "codex.exe") || strings.EqualFold(real, self) {
		os.Exit(2)
	}
	cmd := childCommand(real, args)
	if serveStdio(args) {
		retryInterval := defaultRetryInterval
		gate := func() string { return trayEpoch(dir) }
		approve := func() bool { return autoApproveEnabled(dir) }
		notify := func(id, msg string) { record(dir, id, msg) }
		hb := func(count int, sessions []string) { writePulse(dir, count, sessions) }
		if os.Getenv("WATCHDOG_TEST") == "1" && filepath.Base(home) == "CODEX_HOME" && strings.HasPrefix(filepath.Base(filepath.Dir(home)), "wdlab-") && os.Getenv("CODEX_INTERNAL_ORIGINATOR_OVERRIDE") == "" {
			retryInterval = 300 * time.Millisecond
			gate = func() string { return "isolated" }
			approve = func() bool { return os.Getenv("WATCHDOG_AUTO_APPROVE") != "0" }
			notify = func(id, msg string) {
				if len(id) > 8 {
					id = id[len(id)-8:]
				}
				fmt.Fprintln(os.Stderr, id, msg)
			}
			hb = func(int, []string) {}
		}
		err = runBridge(cmd, home, gate, approve, notify, hb, retryInterval)
	} else {
		cmd.Stdin, cmd.Stdout = os.Stdin, os.Stdout
		err = cmd.Run()
	}
	if err != nil {
		if result, ok := err.(*exec.ExitError); ok {
			os.Exit(result.ExitCode())
		}
		os.Exit(1)
	}
}
