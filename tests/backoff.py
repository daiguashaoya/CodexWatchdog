"""Check real retry intervals and live strategy changes on a loopback provider.

Run python tests/backoff.py [path-to-CodexWatchdog.exe]. Takes about 3m40s.
"""
import time

from e2e import Case, Client, binaries, check, sandbox
from production import desktop_args, pulse, start


def select_mode(state, mode):
    pending = state / "retry-mode.pending"
    pending.write_text(mode, encoding="ascii")
    for attempt in range(20):
        try:
            pending.replace(state / "retry-mode")
            return
        except PermissionError:
            if attempt == 19:
                raise
            time.sleep(.005)


def run(exe, codex):
    with sandbox(exe, codex, desktop_args) as (root, mock, proc):
        state = root / "watchdog"
        with pulse(state):
            client = Client(proc, mock, send_initialized=False)
            select_mode(state, "fixed")
            # Switch after the third failure, while the fixed timer is already
            # running. After two full minute waits, switch back while waiting.
            delays = [5, 5, 10, 10, 30, 30, 60, 60, 5]
            case = Case("backoff", ["503"] * len(delays) + ["ok"], ["failed"] * len(delays) + ["completed"])
            start(client, root, case)
            for i, seconds in enumerate(delays, 1):
                check(client.wait(lambda: len(case.completed) >= i, 8), f"Missing failure {i}")
                check(case.completed[i - 1]["status"] == "failed", f"Turn {i} did not fail")
                if i in (3, 9):
                    client.wait(lambda: False, 2.5)
                    select_mode(state, "backoff" if i == 3 else "fixed")
                check(client.wait(lambda: len(case.calls) > i, seconds + 4), f"Retry {i} timed out")
                gap = case.calls[i].when - case.calls[i - 1].when
                check(seconds - .05 <= gap < seconds + 2, f"Retry {i}: expected {seconds}s, got {gap:.3f}s")
                print(f"Retry {i}: {gap:.3f}s", flush=True)
            check(client.wait(lambda: len(case.completed) == len(case.expected), 5), "No final success")
            check([t["status"] for t in case.completed] == case.expected, "Unexpected turns")
            check(len(case.calls) == len(case.expected) and not mock.unexpected.is_set(), "Unexpected HTTP calls")
            users = [p["turnId"] for m, p in case.events if m == "item/started" and p["item"]["type"] == "userMessage"]
            check(users == [case.turn] and all(c.original_prompt for c in case.calls), "Changed user history")
            print("PASS production backoff, repeated 60s waits and live switches in both directions")


if __name__ == "__main__":
    run(*binaries(__doc__))
