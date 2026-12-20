"""Exercise recovery after a disposable paginated rollout shrinks.

Run python tests/stale_history.py [path-to-CodexWatchdog.exe].
Only the synthetic padding in the isolated test home is rewritten.
"""
import time
from pathlib import Path

from e2e import Case, Client, binaries, check, sandbox, verify


def latest(client, tid):
    return client.call("thread/turns/list", {
        "threadId": tid, "sortDirection": "desc", "itemsView": "notLoaded", "limit": 1,
    })["data"][0]


def prepare(client, root, case):
    thread = client.call("thread/start", {
        "cwd": str(root), "modelProvider": "loopback", "model": "gpt-5.4",
        "approvalPolicy": "on-request", "sandbox": "read-only", "ephemeral": False,
    })["thread"]
    tid = thread["id"]
    previous = Case(case.name, ["ok"], ["completed"])
    client.mock.cases[tid] = previous
    padding = "Z" * 128000
    client.call("turn/start", {"threadId": tid, "input": [{"type": "text", "text": padding}]})
    check(client.wait(lambda: bool(previous.completed), 8), "Setup turn timed out")
    indexed = latest(client, tid)
    check(indexed["id"] == previous.completed[0]["id"] and indexed["status"] == "completed",
          "Setup turn was not indexed")
    thread = client.call("thread/read", {"threadId": tid})["thread"]
    path = Path(thread["path"]).resolve()
    check(path.is_relative_to((root / "CODEX_HOME" / "sessions").resolve())
          and tid in path.name and path.suffix == ".jsonl", "Expected an isolated rollout")
    data = path.read_bytes()
    check(padding.encode() in data, "Missing fixture padding")
    path.write_bytes(data.replace(padding.encode(), b"Z"))
    client.mock.cases[tid] = case
    return tid, indexed


def run(exe, codex):
    cases = [Case("upstream", ["429", "ok"], ["failed", "completed"]),
             Case("limit", ["100", "compact", "ok"], ["failed", "completed", "completed"]),
             Case("takeover", ["503", "ok"], ["failed", "completed"])]
    with sandbox(exe, codex) as (root, mock, proc):
        client = Client(proc, mock)
        fixtures = [prepare(client, root, case) for case in cases]
        # The previous turn must have ended strictly before the new turn began.
        time.sleep(max(0, max(old["completedAt"] for _, old in fixtures) + 1.1 - time.time()))
        for (tid, old), case in zip(fixtures, cases):
            case.turn = client.call("turn/start", {
                "threadId": tid, "turnTrigger": "composer",
                "input": [{"type": "text", "text": "WD-CASE-" + case.name}],
            })["turn"]["id"]
            check(client.wait(lambda: bool(case.completed), 8), "Failure timed out")
            if case.name == "upstream":
                check("429" in case.completed[0]["error"]["message"], "Expected a rate-limit error")
            check(latest(client, tid)["id"] == old["id"], "App Server did not reproduce a stale index")
            if case.name == "takeover":
                case.manual_turn = client.call("turn/start", {
                    "threadId": tid, "input": [{"type": "text", "text": "WD-MANUAL-TAKEOVER"}],
                })["turn"]["id"]
        client.wait(lambda: all(len(c.completed) >= len(c.expected) for c in cases), 8)
        client.wait(lambda: False, 1)
        check(not mock.unexpected.is_set(), "Unexpected endpoint, thread or authorization header")
        for case in cases:
            verify(case)
        print("PASS stale history with HTTP 429, compaction and manual takeover")


if __name__ == "__main__":
    run(*binaries(__doc__))
