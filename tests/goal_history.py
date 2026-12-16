"""Check manual turns after inactive goals using a disposable loopback App Server.

Run python tests/goal_history.py [path-to-CodexWatchdog.exe].
"""
import time

from e2e import Case, Client, binaries, check, sandbox, verify
from production import start


def set_goal(client, tid, status):
    goal = client.call("thread/goal/set", {
        "threadId": tid, "origin": "user", "objective": "WD-OLD-GOAL", "status": status,
    })["goal"]
    check(goal["threadId"] == tid and goal["status"] == status, "Incorrect goal fixture")
    return goal


def prepare(client, root, name, status):
    # Finish a real prior turn so the new composer turn shares a persisted thread.
    previous = Case(name, ["ok"], ["completed"])
    tid = start(client, root, previous)
    check(client.wait(lambda: bool(previous.completed), 8), f"{name}: setup timed out")
    check(previous.completed[0]["status"] == "completed", f"{name}: setup failed")
    return tid, set_goal(client, tid, status)


def run(exe, codex):
    cases = [
        ("paused", Case("upstream", ["503", "ok"], ["failed", "completed"])),
        ("blocked", Case("limit", ["100", "compact", "ok"], ["failed", "completed", "completed"])),
        ("paused", Case("stream", ["stream", "ok"], ["failed", "completed"])),
        ("paused", Case("persistent", ["503", "503", "503", "503", "503", "ok"], ["failed"] * 5 + ["completed"])),
        ("blocked", Case("pause-during-wait", ["503", "ok"], ["failed"])),
    ]
    with sandbox(exe, codex) as (root, mock, proc):
        client = Client(proc, mock)
        goals = {}
        for status, case in cases:
            tid, goal = prepare(client, root, case.name, status)
            goals[tid] = goal
            mock.cases[tid] = case

        # App Server timestamps have one-second resolution. Avoid ambiguous ties.
        newest = max(g["updatedAt"] for g in goals.values())
        time.sleep(max(0, newest + 1.1 - time.time()))
        for tid, case in mock.cases.items():
            turn = client.call("turn/start", {
                "threadId": tid, "turnTrigger": "composer",
                "input": [{"type": "text", "text": "WD-CASE-" + case.name}],
            })["turn"]
            case.turn = turn["id"]
            check(turn["rootTurnId"] == case.turn, f"{case.name}: expected a new root turn")
            if case.name == "pause-during-wait":
                check(client.wait(lambda: bool(case.completed), 8), "Pause fixture timed out")
                goals[tid] = set_goal(client, tid, "paused")

        client.wait(lambda: all(len(c.completed) >= len(c.expected) for _, c in cases), 15)
        client.wait(lambda: False, 1)  # Include the 300 ms retry window after a fresh pause.
        check(not mock.unexpected.is_set(), "Unexpected endpoint, thread or authorization header")
        for tid, case in mock.cases.items():
            current = client.call("thread/goal/get", {"threadId": tid})["goal"]
            check(current == goals[tid], f"{case.name}: stored goal changed during recovery")
        failures = []
        for _, case in cases:
            try:
                verify(case)
            except AssertionError as err:
                failures.append(str(err))
        check(not failures, "\n".join(failures))


if __name__ == "__main__":
    run(*binaries(__doc__))
