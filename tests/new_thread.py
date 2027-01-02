"""Check new-thread recovery using only the installed App Server and loopback HTTP."""
import json
from pathlib import Path

from e2e import Case, Client, binaries, check, sandbox
from production import pulse, start
from autocompact import configure


def run(exe, codex):
    with sandbox(exe, codex, configure) as (root, mock, proc):
        state = root / "watchdog"
        with pulse(state):
            client = Client(proc, mock, send_initialized=False)
            log = state / "events.jsonl"
            mode = state / "limit-mode"
            created = []

            def new_thread(tid):
                created.append(tid)
                mock.cases[tid] = Case("handoff", [outcome], [])
                return mock.cases[tid]

            mock.on_new_thread = new_thread
            for name, modes, preference, outcome in [
                ("direct", ["no_compact"], None, "ok"),
                ("250k", ["ctx_250k"], "compact", "ok"),
                ("250k-after-retry", ["503", "ctx_250k"], "compact", "ok"),
                ("250k-no-loop", ["ctx_250k"], "newThread", "ctx_250k"),
                ("compact-failed", ["calls", "no_compact"], "compact", "ok"),
                ("chosen", ["calls"], "newThread", "ok"),
                ("api-after-retry", ["503", "api_calls"], "newThread", "ok"),
                ("api-no-loop", ["api_calls"], "newThread", "api_calls"),
                ("context", ["ctx_limit"], "newThread", "ok"),
                ("before-input", ["inflate", "no_compact"], "compact", "ok"),
                ("manual-compact", ["ok", "no_compact"], "compact", "ok"),
                ("no-loop", ["no_compact"], "newThread", "no_compact"),
            ]:
                if preference:
                    mode.write_text(preference, encoding="ascii")
                case = Case(name, modes, [])
                before = len(created)
                tid = start(client, root, case)
                expected = "WD-CASE-" + name
                if name == "before-input":
                    check(client.wait(lambda: bool(case.completed), 6), "Warmup failed")
                    expected = "WD-NEWEST-未写入历史的请求"
                    client.call("turn/start", {"threadId": tid, "input": [{"type": "text", "text": expected}]})
                if name == "manual-compact":
                    check(client.wait(lambda: bool(case.completed), 6), "Warmup failed")
                    client.call("thread/compact/start", {"threadId": tid})
                check(client.wait(lambda: len(case.completed) >= len(modes), 14), f"{name}: missing old turn")
                check(client.wait(lambda: len(created) > before or len(case.calls) > len(modes), 9),
                      f"{name}: no new thread\n" + (log.read_text("utf-8") if log.exists() else ""))
                check(len(case.calls) == len(modes) and len(created) == before + 1,
                      f"{name}: retried old thread or duplicated creation")
                new_id = created[-1]
                new = mock.cases[new_id]
                check(new_id != tid and client.wait(lambda: bool(new.completed), 6), "No new turn")
                check(new.completed[0]["status"] == ("completed" if outcome == "ok" else "failed"), "Wrong new result")
                gap = new.calls[0].when - case.calls[-1].when
                if modes[-1] in ("no_compact", "ctx_250k"):
                    check(gap < 4.9, f"{name}: direct handoff waited for a retry")
                th = client.call("thread/read", {"threadId": new_id, "includeTurns": True})["thread"]
                listed = {t["id"] for t in client.call("thread/list", {"limit": 50})["data"]}
                check({tid, new_id} <= listed, f"{name}: original or new thread missing from list")
                check(th["cwd"] == str(root) and th["modelProvider"] == "loopback" and th["model"] == "gpt-5.4"
                      and not th["ephemeral"] and not th["parentThreadId"] and not th["forkedFromId"], "Wrong workspace or lineage")
                users = [i for t in th["turns"] for i in t["items"] if i["type"] == "userMessage"]
                check(len(users) == 1 and len(th["turns"]) == 1, "Old history copied or duplicate input")
                path = Path(th["path"]).resolve()
                check(path.is_relative_to((root / "CODEX_HOME" / "sessions").resolve()), "Unexpected rollout path")
                contexts = [r["payload"] for r in map(json.loads, path.read_text("utf-8").splitlines())
                            if r["type"] == "turn_context"]
                check(contexts and contexts[-1]["approval_policy"] == "on-request"
                      and contexts[-1]["sandbox_policy"]["type"] == "read-only", "Handoff changed access")
                text = "".join(p["text"] for p in users[0]["content"] if p["type"] == "text")
                check("codex://threads/" + tid in text and expected in text and "WD-OK-" not in text,
                      f"{name}: missing latest request/link or copied assistant output")
                if name == "before-input":
                    check("WD-CASE-before-input" not in text, "Replayed stale user request")
                client.wait(lambda: False, 5.6 if outcome != "ok" else .45)
                check(len(created) == before + 1 and len(case.calls) == len(modes) and len(new.calls) == 1,
                      f"{name}: duplicate recovery")
                if modes[-1] == "api_calls":
                    notices = [json.loads(line) for line in log.read_text("utf-8").splitlines()]
                    original = [n["Message"] for n in notices if n["Session"] == tid[-8:]]
                    check(sum("待核对后开新对话" in m for m in original) == 1
                          and sum("静默续跑请求已受理" in m for m in original) == modes.count("503"),
                          f"{name}: wrong recovery route for the API limit")
                print(f"PASS {name} old={len(case.calls)} new=1 handoff={gap:.2f}s", flush=True)
            check(not mock.unexpected.is_set(), "Unexpected provider request")
            check(all(s not in log.read_text("utf-8") for s in ("WD-CASE-", "WD-NEWEST-", "codex://", "WD-OK-")),
                  "User text or full thread ID in notice log")
            # A default installation must use stepped intervals without a saved retry-mode.
            check(not (state / "retry-mode").exists(), "Default has been overridden")
            case = Case("default", ["503", "503", "503", "ok"], [])
            start(client, root, case)
            check(client.wait(lambda: len(case.completed) == 4, 27), "Default backoff timed out")
            gaps = [b.when - a.when for a, b in zip(case.calls, case.calls[1:])]
            check(len(gaps) == 3 and all(d - .05 <= g < d + 2 for d, g in zip([5, 5, 10], gaps)), "Wrong default delay")
            print("PASS default backoff gaps", [round(g, 2) for g in gaps])


if __name__ == "__main__":
    run(*binaries(__doc__))
