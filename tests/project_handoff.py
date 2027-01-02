"""Verify durable project membership on the installed App Server, with isolated data."""
from pathlib import Path
import json
import uuid

from e2e import Case, Client, binaries, check, sandbox
from production import desktop_args, pulse


def run(exe, codex):
    with sandbox(exe, codex, desktop_args) as (root, mock, proc), pulse(root / "watchdog"):
        client = Client(proc, mock, send_initialized=False)
        projects = []
        for folder in ("项目 A", "项目 B"):
            cwd = root / folder
            cwd.mkdir()
            project = client.call("project/create", {
                "name": folder, "roots": [{"path": str(cwd)}], "idempotencyKey": str(uuid.uuid4()),
            })["project"]
            projects.append((cwd, project["id"]))

        def listed(pid):
            return {t["id"] for t in client.call("thread/list", {"projectId": pid, "limit": 30})["data"]}

        created = []

        def on_new_thread(tid):
            created.append(tid)
            mock.cases[tid] = Case("new", ["ok"], [])
            return mock.cases[tid]

        mock.on_new_thread = on_new_thread
        for index, explicit, trigger in (
            (1, True, "ctx_250k"), (0, False, "ctx_250k"),
            (0, True, "no_compact"), (1, True, "calls"), (0, False, "no_compact"),
            (0, True, "api_calls"), (1, False, "api_calls"),
        ):
            cwd, pid = projects[index]
            if trigger in ("calls", "api_calls"):
                (root / "watchdog" / "limit-mode").write_text("newThread", encoding="ascii")
            params = {"cwd": str(cwd), "modelProvider": "loopback", "model": "gpt-5.4", "permissions": ":workspace",
                      "approvalPolicy": "on-request", "approvalsReviewer": "user", "ephemeral": False}
            if explicit:
                params["projectId"] = pid
            src = client.call("thread/start", params)["thread"]
            tid = src["id"]
            check(src["projectId"] == (pid if explicit else None), "Incorrect project fixture")
            prompt = "WD-PROJECT-" + str(uuid.uuid4())
            old = mock.cases[tid] = Case("original", [trigger], [])
            before = len(created)
            client.call("turn/start", {"threadId": tid, "turnTrigger": "composer",
                                       "input": [{"type": "text", "text": prompt}]})
            check(client.wait(lambda: len(old.calls) > 1 or
                              (len(created) > before and mock.cases[created[-1]].completed), 12),
                  f"{trigger}: no new conversation in project")
            check(len(old.calls) == 1, f"{trigger}: retried or compacted the old conversation")
            new_id = created[-1]
            dst = client.call("thread/read", {"threadId": new_id, "includeTurns": True})["thread"]
            check(dst["projectId"] == pid and Path(dst["cwd"]) == cwd, "New thread lost project or cwd")
            members = listed(pid)
            check(new_id in members and (tid in members) == explicit and new_id not in listed(projects[1-index][1])
                  and new_id not in listed(None), "Wrong project list membership or source thread modified")
            users = [i for t in dst["turns"] for i in t["items"] if i["type"] == "userMessage"]
            check(len(users) == 1 and prompt in users[0]["content"][0]["text"]
                  and "codex://threads/" + tid in users[0]["content"][0]["text"], "Crossed tasks")
            path = Path(dst["path"]).resolve()
            check(path.is_relative_to((root / "CODEX_HOME" / "sessions").resolve()), "Unexpected rollout")
            contexts = [r["payload"] for r in map(json.loads, path.read_text("utf-8").splitlines())
                        if r["type"] == "turn_context"]
            check(contexts[-1]["active_permission_profile"]["id"] == ":workspace"
                  and contexts[-1]["approval_policy"] == "on-request", "Changed permission profile")
            check(len(created) == before + 1 and len(old.calls) == 1 and not mock.unexpected.is_set(),
                  "Unexpected provider request")
            print(f"PASS project {index + 1} explicit={explicit} trigger={trigger}", flush=True)


if __name__ == "__main__":
    run(*binaries(__doc__))
