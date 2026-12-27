"""Exercise real App Server goal continuations against the loopback provider.

Run python tests/goal_resume.py [path-to-CodexWatchdog.exe].
"""
from e2e import Case, Client, binaries, check, sandbox
from production import start


def exercise(client, root, name, modes, pause=None):
    # Persist a normal user message, then let goal/set alone start the goal.
    prior = Case(name, ["ok"], ["completed"])
    tid = start(client, root, prior)
    check(client.wait(lambda: bool(prior.completed), 8), f"{name}: initial turn timed out")
    case = Case(name, modes, [])
    client.mock.cases[tid] = case

    def set_status(status, origin="user", **kwargs):
        return client.call("thread/goal/set", {"threadId": tid, "origin": origin,
                                              "status": status, **kwargs})["goal"]

    def get_goal():
        return client.call("thread/goal/get", {"threadId": tid})["goal"]

    initial = set_status("active", objective="WD-GOAL-" + name, tokenBudget=20000)
    check(client.wait(lambda: bool(case.completed), 8), f"{name}: no failed turn")
    check(case.completed[0]["status"] == "failed", f"{name}: expected a failure")
    if pause:
        set_status("paused", pause)
    if pause == "user" or modes[0] == "401":
        client.wait(lambda: False, 1)
        expected = "paused" if pause else "blocked"
        check(len(case.calls) == 1 and get_goal()["status"] == expected,
              f"{name}: goal unexpectedly restarted")
    else:
        # The recovered request succeeds. A further goal-driven request must
        # start on its own and remain in flight until we close the fixture.
        check(client.wait(lambda: len(case.calls) >= len(modes), 10), f"{name}: goal did not continue")
        current = get_goal()
        check(current["status"] == "active" and current["tokensUsed"] > 0,
              f"{name}: goal inactive or usage not counted")
        check(all(current[key] == initial[key] for key in ("threadId", "objective", "createdAt", "tokenBudget")),
              f"{name}: original goal or budget changed")
        if "compact" in modes:
            check(case.calls[-2].summary, f"{name}: missing compacted context")
        set_status("complete")
        case.release.set()
        check(client.wait(lambda: len(case.completed) >= len(modes), 8), f"{name}: last turn did not finish")
        client.wait(lambda: False, .5)
        check(len(case.calls) == len(modes) and get_goal()["status"] == "complete",
              f"{name}: duplicate request or completed goal restarted")
        check([t["status"] for t in case.completed] == ["failed"] + ["completed"] * (len(modes) - 1),
              f"{name}: unexpected turn sequence")
    check(not any(p["item"]["type"] == "userMessage" for m, p in case.events if m == "item/started"),
          f"{name}: injected a user message")
    print(f"PASS {name:<23} HTTP={len(case.calls)}", flush=True)


def run(exe, codex):
    with sandbox(exe, codex) as (root, mock, proc):
        client = Client(proc, mock)
        exercise(client, root, "blocked", ["503", "ok", "hold"])
        exercise(client, root, "auto-paused", ["stream", "ok", "hold"], "automatic")
        exercise(client, root, "auto-paused-compact", ["100", "compact", "ok", "hold"], "automatic")
        exercise(client, root, "user-paused", ["503", "hold"], "user")
        exercise(client, root, "auth-error", ["401", "hold"])
        check(not mock.unexpected.is_set(), "Unexpected endpoint, thread or authorization header")


if __name__ == "__main__":
    run(*binaries(__doc__))
