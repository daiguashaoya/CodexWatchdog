"""Exercise the production bridge with Desktop-style arguments in an isolated lab.

Run python tests/production.py [path-to-CodexWatchdog.exe]. No GUI or changes to
Desktop. A temporary heartbeat file substitutes for the tray's timer.
"""
import json
import threading
import time
import uuid
from contextlib import contextmanager

from e2e import Case, Client, binaries, check, sandbox, verify


def desktop_args(root, env, _port):
    env.pop("WATCHDOG_TEST")
    env["CODEX_INTERNAL_ORIGINATOR_OVERRIDE"] = "Codex Desktop"
    state = root / "watchdog"
    state.mkdir()
    env["WATCHDOG_STATE"] = str(state)
    # Match the app's CLI even though the isolated config has analytics disabled.
    return ["-c", "features.code_mode_host=true", "app-server", "--analytics-default-enabled"]


@contextmanager
def pulse(state):
    path = state / "monitor"
    stop = threading.Event()
    lock = threading.Lock()
    epoch = uuid.uuid4().hex

    def write(value=None):
        nonlocal epoch
        with lock:
            if value is None and path.exists():
                path.touch()
                return
            if value is not None:
                epoch = value
            pending = path.with_suffix(".pending")
            pending.write_text(epoch, encoding="ascii")
            # Windows can temporarily deny rename while the bridge is reading.
            for attempt in range(20):
                try:
                    pending.replace(path)
                    break
                except PermissionError:
                    if attempt == 19:
                        raise
                    time.sleep(.005)

    def loop():
        while not stop.wait(1):
            write()

    write()
    timer = threading.Thread(target=loop, daemon=True)
    timer.start()
    try:
        yield write
    finally:
        stop.set()
        timer.join()


def start(client, root, case):
    thread = client.call("thread/start", {"cwd": str(root), "modelProvider": "loopback", "model": "gpt-5.4",
                                          "approvalPolicy": "on-request", "approvalsReviewer": "user",
                                          "sandbox": "read-only", "ephemeral": False})["thread"]
    tid = thread["id"]
    check(tid not in client.mock.cases and thread["modelProvider"] == "loopback", "Incorrect provider")
    client.mock.cases[tid] = case
    content = [{"type": "text", "text": "WD-CASE-" + case.name}]
    case.turn = client.call("turn/start", {"threadId": tid, "input": content})["turn"]["id"]
    return tid


def run(exe, codex):
    with sandbox(exe, codex, desktop_args) as (root, mock, proc):
        state = root / "watchdog"
        # This suite explicitly measures the optional fixed interval.
        (state / "retry-mode").write_text("fixed", encoding="ascii")
        heart = state / f"bridge-{proc.pid}"
        log = state / "events.jsonl"
        with pulse(state) as write:
            # Desktop 26.1209 proceeds immediately after the initialize reply.
            client = Client(proc, mock, send_initialized=False)
            check(client.wait(heart.exists, 5), "Production bridge heartbeat missing")
            paused = Case("pause-resume", ["503", "ok"], ["failed"])
            paused_id = start(client, root, paused)
            check(client.wait(lambda: bool(paused.completed) and log.exists() and heart.read_text("ascii") == "1", 4),
                  "No pending retry")
            check(paused_id[-8:] in log.read_text("utf-8"), "Pending retry not recorded")
            # Both writes can happen inside a single 50-ms scheduling tick.
            # Changed epoch must invalidate the timer even if pause wasn't seen.
            write("")
            write(uuid.uuid4().hex)
            check(client.wait(lambda: heart.read_text("ascii") == "0", 3), "Old generation's retry survived resume")
            offline = Case("while-paused", ["503", "ok"], ["failed"])
            write("")
            start(client, root, offline)
            check(client.wait(lambda: bool(offline.completed), 5), "No paused turn")
            write(uuid.uuid4().hex)
            cases = [Case("upstream", ["503", "ok"], ["failed", "completed"]),
                     Case("limit", ["100", "compact", "ok"], ["failed", "completed", "completed"]),
                     Case("normal", ["ok"], ["completed"])]
            ids = [start(client, root, c) for c in cases]
            check(client.wait(lambda: heart.read_text("ascii") == "2", 4), "Unexpected live task count")
            check(client.wait(lambda: all(len(c.completed) >= len(c.expected) for c in cases), 15),
                  "Production bridge did not complete the expected recoveries")
            check(client.wait(lambda: heart.read_text("ascii") == "0", 4), "Heartbeat did not return to zero")
            first_log = log.read_text("utf-8")
            entries = [json.loads(line) for line in first_log.splitlines()]
            check(all(any(entry["Session"] == tid[-8:] for entry in entries) for tid in ids[:2]),
                  "Production events missing or routed to another thread")
            check(all(x not in first_log for x in ("WD-CASE-", "WD-SUMMARY-", "WD-OK-", "127.0.0.1",
                                                     "Upstream request failed", "Maximum of 100 turns")),
                  "Unexpected request content in the local notification log")
            incomplete = Case("incomplete-status", ["incomplete", "ok"], ["completed", "completed"])
            incomplete_id = start(client, root, incomplete)
            check(client.wait(lambda: len(incomplete.completed) == 2, 15),
                  "Final INCOMPLETE status did not trigger a silent continuation")
            check(client.wait(lambda: heart.read_text("ascii") == "0", 4),
                  "Incomplete-status continuation remained active")
            persistent = Case("persistent", ["503", "429", "503", "503", "503", "ok"],
                              ["failed"] * 5 + ["completed"])
            persistent_id = start(client, root, persistent)
            if not client.wait(lambda: len(persistent.completed) >= len(persistent.expected), 38):
                notices = [json.loads(line)["Message"] for line in log.read_text("utf-8").splitlines()]
                raise AssertionError(f"Retry cycle timed out after {len(persistent.calls)} HTTP calls. "
                                     f"Last notices: {notices[-4:]}. Active: {heart.read_text('ascii')}")
            check(client.wait(lambda: heart.read_text("ascii") == "0", 4), "Still retrying after recovery")
            for tid, case in zip([*ids, incomplete_id, persistent_id], [*cases, incomplete, persistent]):
                turns = client.call("thread/turns/list", {
                    "threadId": tid, "itemsView": "full", "sortDirection": "asc",
                })["data"]
                check([t["id"] for t in turns] == [t["id"] for t in case.completed],
                      f"{case.name}: missing persisted turns")
                users = [t["id"] for t in turns for item in t["items"] if item["type"] == "userMessage"]
                check(users == [case.turn], f"{case.name}: unexpected persisted user messages")
            # End the timer but leave a fresh monitor file. It must expire before
            # a five-second retry, cancelling the pending retry on tray failure.
            stale = Case("stale-heartbeat", ["503", "ok"], ["failed"])
            write(uuid.uuid4().hex)
            stale_id = start(client, root, stale)
            check(client.wait(lambda: bool(stale.completed), 4), "Missing stale-heartbeat turn")
            check(stale_id[-8:] in log.read_text("utf-8"), "Stale-heartbeat retry never scheduled")
        client.wait(lambda: False, 5.7)
        check(not mock.unexpected.is_set(), "Unexpected endpoint, thread or authorization header")
        for case in [paused, offline, *cases, incomplete, persistent, stale]:
            verify(case, retry_interval=5)
        print("PASS fixed 5s retries, silent history, pending retry invalidation, heartbeats, redacted events")


if __name__ == "__main__":
    run(*binaries(__doc__))
