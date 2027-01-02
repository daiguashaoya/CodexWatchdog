"""Exercise Desktop resume and successive handoffs with a disposable local provider."""
import json
from pathlib import Path
import uuid

from e2e import Case, Client, binaries, check, sandbox
from production import desktop_args, pulse, start


def reopen(client, tid, case, heartbeat):
    try:
        check(client.wait(lambda: heartbeat.exists() and heartbeat.read_text("ascii") == "1", 4),
              "No live task before resume")
        for exclude in (False, True):
            result = client.call("thread/resume", {"threadId": tid, "excludeTurns": exclude})
            thread = result["thread"]
            check(thread["id"] == tid and thread["status"]["type"] == "active", "Resumed wrong task")
        client.wait(lambda: False, 1.4)  # Let the production heartbeat refresh after goal sync.
        check(heartbeat.read_text("ascii") == "1", "Reopening the running conversation lost tracking")
    finally:
        case.release.set()


def run(exe, codex):
    with sandbox(exe, codex, desktop_args) as (root, mock, proc), pulse(root / "watchdog"):
        state = root / "watchdog"
        (state / "limit-mode").write_text("newThread", encoding="ascii")
        heartbeat = state / f"bridge-{proc.pid}"
        log = state / "events.jsonl"
        client = Client(proc, mock, send_initialized=False)
        ordinary = Case("reopen", ["hold-503", "ok"], [])
        tid = start(client, root, ordinary)
        check(client.wait(ordinary.received.is_set, 6), "No original request")
        reopen(client, tid, ordinary, heartbeat)
        check(client.wait(lambda: len(ordinary.completed) == 2, 9)
              and [t["status"] for t in ordinary.completed] == ["failed", "completed"]
              and len(ordinary.calls) == 2, "No silent recovery after reopen")
        print("PASS reopened ordinary thread recovered after HTTP 503", flush=True)

        cwd = root / "交接项目"
        cwd.mkdir()
        pid = client.call("project/create", {"name": cwd.name, "roots": [{"path": str(cwd)}],
                                             "idempotencyKey": str(uuid.uuid4())})["project"]["id"]
        first = client.call("thread/start", {"cwd": str(cwd), "projectId": pid, "model": "gpt-5.4",
                                             "modelProvider": "loopback", "permissions": ":workspace",
                                             "approvalPolicy": "on-request", "ephemeral": False})["thread"]["id"]
        mock.cases[first] = Case("source", ["calls"], [])
        prompt = "WD-CHAIN-" + str(uuid.uuid4())
        chain = [first]
        # The first two successors actually run a command. The last fails on its first request.
        modes = [["approval", "hold-api_calls"], ["approval", "ctx_250k"], ["calls"]]

        def next_thread(new_id):
            index = len(chain) - 1
            chain.append(new_id)
            case = mock.cases[new_id] = Case("successor", modes[index] if index < len(modes) else ["ok"], [])
            return case

        mock.on_new_thread = next_thread
        client.call("turn/start", {"threadId": first, "turnTrigger": "composer",
                                   "input": [{"type": "text", "text": prompt}]})
        check(client.wait(lambda: len(chain) >= 2 and len(mock.cases[chain[1]].calls) == 2, 14),
              "First successor did not get to the second request")
        reopen(client, chain[1], mock.cases[chain[1]], heartbeat)
        check(client.wait(lambda: len(chain) >= 4 and mock.cases[chain[3]].completed, 15),
              "Missing handoff after progress")
        check(client.wait(lambda: "避免重复创建" in log.read_text("utf-8"), 9), "Missing loop guard")
        check(len(chain) == len(set(chain)) == 4 and not mock.unexpected.is_set(), "Extra or duplicate thread")
        check([len(mock.cases[t].calls) for t in chain] == [1, 2, 2, 1], "Unexpected retry or missing work")
        for i, tid in enumerate(chain[1:], 1):
            case = mock.cases[tid]
            if i < 3:
                check(any(m == "item/completed" and p["item"]["type"] == "commandExecution"
                          and p["item"]["status"] == "completed" for m, p in case.events), "Command did not run")
            dst = client.call("thread/read", {"threadId": tid, "includeTurns": True})["thread"]
            check(dst["projectId"] == pid and Path(dst["cwd"]) == cwd and dst["modelProvider"] == "loopback"
                  and dst["model"] == "gpt-5.4", "Project or model changed")
            users = [item for turn in dst["turns"] for item in turn["items"] if item["type"] == "userMessage"]
            check(len(users) == 1 and len(dst["turns"]) == 1, "Extra input or history")
            text = users[0]["content"][0]["text"]
            check(text.count(prompt) == 1 and text.count("codex://threads/") == 1
                  and "codex://threads/" + chain[i-1] in text, "Nested handoff or lost original request")
            path = Path(dst["path"]).resolve()
            check(path.is_relative_to((root / "CODEX_HOME" / "sessions").resolve()), "Unexpected rollout")
            contexts = [r["payload"] for r in map(json.loads, path.read_text("utf-8").splitlines())
                        if r["type"] == "turn_context"]
            check(contexts[-1]["approval_policy"] == "on-request"
                  and contexts[-1]["active_permission_profile"]["id"] == ":workspace", "Changed permissions")
        check(all(s not in log.read_text("utf-8") for s in (prompt, "codex://", "WD-APPROVAL-PROBE")),
              "Leaked prompt or tool content into notices")
        print("PASS 100 calls → reopen + work → 100 API calls → work → 250K → immediate limit stopped", flush=True)


if __name__ == "__main__":
    run(*binaries(__doc__))
