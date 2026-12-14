"""Optional Windows test. Requires pywin32 and a packaged Codex Desktop.

Start one isolated Desktop instance with no user config and check the heartbeat
of its own App Server bridge. No input is simulated. No model turn is submitted.
"""
import ctypes
from ctypes import wintypes
import os
from pathlib import Path
import subprocess
import tempfile
import time
import uuid

import win32api
import win32con
import win32job
import win32process

from e2e import binaries, check, isolated_environment


def test_environment(root, codex, exe, name):
    env = isolated_environment(root, codex, 1)
    del env["WATCHDOG_TEST"]
    for key, leaf in [("APPDATA", "Roaming"), ("LOCALAPPDATA", "Local")]:
        folder = Path(env["USERPROFILE"]) / "AppData" / leaf
        folder.mkdir(parents=True, exist_ok=True)
        env[key] = str(folder)
    for key in ("PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432", "PROGRAMDATA",
                "PUBLIC", "ALLUSERSPROFILE", "PROCESSOR_IDENTIFIER", "COMPUTERNAME", "USERNAME", "OS"):
        if key in os.environ:
            env[key] = os.environ[key]
    state = root / "watchdog"
    state.mkdir()
    env.update(HOMEDRIVE=root.drive, HOMEPATH=env["USERPROFILE"][len(root.drive):],
               CODEX_CLI_PATH=str(exe), WATCHDOG_STATE=str(state),
               CODEX_ELECTRON_USER_DATA_PATH=str(root / "electron"), CODEX_ELECTRON_AGENT_RUN_ID=name)
    return env, state


def launch(root, app, exe, codex):
    name = "CodexWatchdogTest" + uuid.uuid4().hex
    env, state = test_environment(root, codex, exe, name)
    user = ctypes.WinDLL("user32", use_last_error=True)
    user.CreateDesktopW.restype = wintypes.HANDLE
    user.CreateDesktopW.argtypes = [wintypes.LPCWSTR, wintypes.LPCWSTR, wintypes.LPVOID,
                                    wintypes.DWORD, wintypes.DWORD, wintypes.LPVOID]
    user.CloseDesktop.argtypes = [wintypes.HANDLE]
    job = win32job.CreateJobObject(None, name + "Job")
    limits = win32job.QueryInformationJobObject(job, win32job.JobObjectExtendedLimitInformation)
    limits["BasicLimitInformation"]["LimitFlags"] |= win32job.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
    win32job.SetInformationJobObject(job, win32job.JobObjectExtendedLimitInformation, limits)
    desktop = user.CreateDesktopW(name, None, None, 0, 0x1ff, None)
    if not desktop:
        raise ctypes.WinError(ctypes.get_last_error())
    try:
        si = win32process.STARTUPINFO()
        si.lpDesktop = "winsta0\\" + name
        si.dwFlags = win32con.STARTF_USESHOWWINDOW
        si.wShowWindow = win32con.SW_HIDE
        args = [str(app), "--user-data-dir=" + str(root / "electron"),
                "--proxy-server=http://127.0.0.1:1", "--disable-background-networking", "--disable-gpu"]
        ph, th, _, _ = win32process.CreateProcess(
            str(app), subprocess.list2cmdline(args), None, None, False,
            win32process.CREATE_SUSPENDED | win32process.CREATE_UNICODE_ENVIRONMENT,
            env, str(app.parent), si)
        try:
            win32job.AssignProcessToJobObject(job, ph)
        except Exception:
            win32api.TerminateProcess(ph, 1)
            raise
        win32process.ResumeThread(th)
        pulses = {}
        for _ in range(90):
            time.sleep(.5)
            check(win32process.GetExitCodeProcess(ph) == 259, "Isolated Desktop exited during startup")
            for path in state.glob("bridge-*"):
                if path.suffix or not path.name[7:].isdigit():
                    continue
                stamp = path.stat().st_mtime_ns
                if path in pulses and stamp > pulses[path] and path.read_text("ascii") == "0":
                    check((root / "electron").is_dir(), "Missing temporary Electron profile")
                    return
                pulses[path] = stamp
        raise TimeoutError("No two successive bridge heartbeats from the isolated Desktop in 45 s")
    finally:
        try:
            win32job.TerminateJobObject(job, 0)
            for _ in range(100):
                stats = win32job.QueryInformationJobObject(job, win32job.JobObjectBasicAccountingInformation)
                if stats["ActiveProcesses"] == 0:
                    break
                time.sleep(.1)
        finally:
            win32api.CloseHandle(job)
            user.CloseDesktop(desktop)


def run(exe, codex):
    app = codex.parents[1] / "ChatGPT.exe"
    if not app.is_file():
        app = codex.parents[1] / "Codex.exe"
    check(app.is_file() and codex.parent.name.lower() == "resources",
          "The codex.exe on PATH must be the bundled Desktop CLI")
    tmp = tempfile.TemporaryDirectory(prefix="wdlab-desktop-")
    try:
        launch(Path(tmp.name).resolve(), app, exe, codex)
    finally:
        # The OS may keep a SQLite file mapped briefly after Electron exits.
        for attempt in range(25):
            try:
                tmp.cleanup()
                break
            except PermissionError:
                if attempt == 24:
                    raise
                time.sleep(.4)
    print("PASS installed Desktop initialized the bridge and refreshed its idle heartbeat. Test profile removed.")


if __name__ == "__main__":
    run(*binaries(__doc__))
