"""Verify silent recovery after App Server compacts before original turn input.

Run python tests/autocompact.py [path-to-CodexWatchdog.exe]. The loopback
provider reports synthetic token usage to trigger real automatic compaction.
"""
import json
from pathlib import Path

from e2e import Case, Client, binaries, check, sandbox
from production import desktop_args, pulse, start


def configure(root, env, port):
    config = root / "CODEX_HOME" / "config.toml"
    config.write_text('model_auto_compact_token_limit = 50000\n' + config.read_text("utf-8"), encoding="utf-8")
    return desktop_args(root, env, port)


def run(exe, codex):
    with sandbox(exe, codex, configure) as (root, mock, proc):
        state = root / "watchdog"
        with pulse(state):
            client = Client(proc, mock, send_initialized=False)
            for terminal in ("prev_unavailable", "incomplete"):
                case = Case("automatic-" + terminal, ["inflate"], [])
                tid = start(client, root, case)
                check(client.wait(lambda: len(case.completed) == 1, 8), "Warmup turn did not complete")
                check(case.completed[0]["status"] == "completed", "Warmup turn failed")
                case.modes.extend(["compact", terminal, "ok"])
                turn_id = client.call("turn/start", {
                    "threadId": tid, "input": [{"type": "text", "text": "WD-AUTOCOMPACT-ORIGINAL"}],
                })["turn"]["id"]
                check(client.wait(lambda: len(case.completed) >= 2, 12), "Automatic compaction turn did not finish")
                log = state / "events.jsonl"
                check(client.wait(lambda: len(case.completed) == 3, 15),
                      "Recovery after automatic compaction was blocked. Notices " +
                      (log.read_text("utf-8") if log.exists() else "missing"))
                client.wait(lambda: False, 1.2)
                expected = ["completed", "failed" if terminal == "prev_unavailable" else "completed", "completed"]
                check([turn["status"] for turn in case.completed] == expected, "Unexpected completed turns")
                check([call.mode for call in case.calls] == ["inflate", "compact", terminal, "ok"],
                      "Unexpected provider calls")
                elapsed = case.calls[-1].when - case.calls[-2].when
                check(4.9 <= elapsed <= 8, "Unexpected recovery delay")
                turns = client.call("thread/turns/list", {
                    "threadId": tid, "itemsView": "full", "sortDirection": "asc",
                })["data"]
                users = [turn["id"] for turn in turns for item in turn["items"] if item["type"] == "userMessage"]
                check(users == [case.turn, turn_id], "Recovery added a user message")
                compactions = [params["turnId"] for method, params in case.events
                               if method == "item/completed" and params["item"]["type"] == "contextCompaction"]
                check(compactions == [turn_id], "Automatic compaction did not belong to the original turn")
                compaction_at = case.position("item/completed", turn_id, "contextCompaction")
                input_at = case.position("item/completed", turn_id, "userMessage")
                check(compaction_at < input_at, "Original user input did not follow automatic compaction")
                thread = client.call("thread/read", {"threadId": tid})["thread"]
                rollout = Path(thread["path"]).resolve()
                check(rollout.is_relative_to((root / "CODEX_HOME" / "sessions").resolve()), "Unexpected rollout path")
                lifecycle = [json.loads(line) for line in rollout.read_text("utf-8").splitlines()]
                types = [(row["payload"].get("item") or {}).get("type") for row in lifecycle
                         if row.get("type") == "event_msg" and row["payload"].get("type") == "item_completed"
                         and row["payload"].get("turn_id") == turn_id]
                check("ContextCompaction" in types and "UserMessage" in types
                      and types.index("ContextCompaction") < types.index("UserMessage"),
                      "Persisted lifecycle did not reproduce the reported event order")
                check(not mock.unexpected.is_set(), "Unexpected provider endpoint or credentials")
                print(f"PASS automatic-{terminal} HTTP=4 continuations=1 user_messages=2 gap(s)={elapsed:.3f}", flush=True)


if __name__ == "__main__":
    run(*binaries(__doc__))
