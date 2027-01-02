"""Self-contained end-to-end checks with the installed Codex and a loopback provider.

Run python tests/e2e.py [path-to-CodexWatchdog.exe]. The client submits one user
turn per thread except for the explicit manual takeover test. Only the watchdog
may request compaction or silent continuation.
"""
import argparse
import http.server
import json
import os
from pathlib import Path
import queue
import shutil
import subprocess
import threading
import time
import uuid
from contextlib import contextmanager
from dataclasses import dataclass, field


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def encode(value):
    return json.dumps(value, ensure_ascii=False).encode("utf-8")


@dataclass
class Request:
    when: float
    mode: str
    original_prompt: bool
    visible_continue: bool
    summary: bool
    other_thread: bool


@dataclass
class Case:
    name: str
    modes: list
    expected: list
    calls: list = field(default_factory=list)
    events: list = field(default_factory=list)
    turn: str = ""
    manual_turn: str = ""
    approval_id: object = None
    received: threading.Event = field(default_factory=threading.Event)
    release: threading.Event = field(default_factory=threading.Event)

    @property
    def completed(self):
        return [p["turn"] for method, p in self.events if method == "turn/completed"]

    def position(self, method, turn_id, kind=None):
        for index, (m, p) in enumerate(self.events):
            if m != method or (p.get("turnId") or p.get("turn", {}).get("id")) != turn_id:
                continue
            if not kind or p.get("item", {}).get("type") == kind:
                return index
        raise AssertionError(f"{self.name}: missing {method} {kind or ''}")


class Provider(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def reply(self, status, data, content_type="application/json"):
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        try:
            self.wfile.write(data)
        except (BrokenPipeError, ConnectionResetError, ConnectionAbortedError):
            pass  # turn/interrupt can close the socket before the fake responds.

    def do_POST(self):
        # The HTTP client sends its own thread-id. Never rely on request order
        # across threads and never store or display raw request content.
        thread_id = self.headers.get("thread-id") or self.headers.get("session-id")
        case = self.server.cases.get(thread_id)
        if not case and thread_id and hasattr(self.server, "on_new_thread"):
            case = self.server.on_new_thread(thread_id)
        if self.path != "/v1/responses" or not case or self.headers.get("Authorization"):
            self.server.unexpected.set()
            self.reply(400, b"{}")
            return
        data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        texts = [p.get("text", "") for m in data["input"] if m.get("role") == "user"
                 for p in m.get("content", []) if isinstance(p, dict)]
        with self.server.lock:
            index = len(case.calls)
            mode = case.modes[min(index, len(case.modes) - 1)]
            case.calls.append(Request(time.monotonic(), mode,
                                      "WD-CASE-" + case.name in texts,
                                      any(t.strip() == "继续" for t in texts),
                                      any("WD-SUMMARY-" + case.name in t for t in texts),
                                      any(t.startswith("WD-CASE-") and t != "WD-CASE-" + case.name
                                          for t in texts)))
            case.received.set()
        if mode == "hold" or mode.startswith("hold-"):
            case.release.wait(35)
            mode = mode.removeprefix("hold-")
        if mode in ("503", "429", "100", "401", "prev_id", "prev_unavailable", "ctx_limit",
                    "calls", "api_calls", "no_compact", "ctx_250k"):
            message = {"503": "Upstream request failed",
                       "429": "Too many requests. Try again later.",
                       "100": "Maximum of 100 turns exceeded. Please compact and try again.",
                       "calls": "GPT 本会话累计调用已达 100 次上限，跨日不清零，重发也可能计次。请新开会话继续，已有合格记录不受影响。",
                       "api_calls": ("GPT 本会话累计 API 调用次数已达 100 次上限。多子代理并发、工具调用或重试都会分别计次，"
                                     "不同于助手回复轮数。跨日不清零。请新开会话继续，已有合格记录不受影响。"),
                       "no_compact": "本站不支持上下文压缩，请直接新开一个会话继续（此前已完成的轮次会自动保留计入通过率）",
                       "ctx_250k": "当前会话上下文已达到或接近 250K 上限，请新开会话继续。此前已通过的会话不受影响，符合平台截断免计条件的短会话不计入通过率。",
                       "401": "Invalid API key: unauthorized",
                       "prev_id": "previous_response_id is not supported for this model; please send the full conversation history.",
                       "prev_unavailable": "previous_response_id is not available for this user",
                       "ctx_limit": "context_length_exceeded: Your input exceeds the context window of this model."}[mode]
            fault = {"503": "server_error", "429": "rate_limit_error",
                     "401": "authentication_error"}.get(mode, "invalid_request_error")
            code = {"503": 503, "429": 429, "401": 401}.get(mode, 400)
            payload = {"error": {"message": message, "type": fault}}
            if mode == "prev_unavailable":
                payload["error"]["code"] = "upstream_request_scoped"
                payload.update(status=400, type="error")
            if mode in ("calls", "api_calls", "no_compact", "ctx_250k"):
                payload["error"]["code"] = "invalid_request_error"
                payload.update(status=400, type="error")
            self.reply(code, encode(payload))
            return
        rid = "resp_" + uuid.uuid4().hex
        mid = "msg_" + uuid.uuid4().hex
        if mode == "compact":
            answer = "WD-SUMMARY-" + case.name
        elif mode == "incomplete":
            answer = "The task still needs work.\nTASK_STATUS: INCOMPLETE"
        else:
            answer = "WD-OK-" + case.name
        item = {"type": "message", "role": "assistant", "id": mid, "status": "completed",
                "content": [{"type": "output_text", "text": answer, "annotations": []}]}
        events = [
            {"type": "response.created", "response": {"id": rid, "status": "in_progress"}},
            {"type": "response.output_item.added", "output_index": 0,
             "item": dict(item, status="in_progress", content=[])},
            {"type": "response.output_text.delta", "item_id": mid, "output_index": 0, "content_index": 0, "delta": answer},
            {"type": "response.output_item.done", "output_index": 0, "item": item},
            {"type": "response.completed", "response": {"id": rid, "status": "completed", "output": [item],
             "usage": {"input_tokens": 100000 if mode == "inflate" else 54,
                       "output_tokens": 6, "total_tokens": 100006 if mode == "inflate" else 60}}},
        ]
        if mode == "stream":
            events = events[:1]  # End the event stream without response.completed.
        if mode == "approval":
            # A harmless command with an explicit approval request. The client
            # only declines it and the test verifies the resulting item status.
            args = {"cmd": "Write-Output WD-APPROVAL-PROBE", "sandbox_permissions": "require_escalated",
                    "justification": "Disposable local test. Always decline."}
            tool = {"type": "function_call", "id": "fc_" + uuid.uuid4().hex, "call_id": "call_" + uuid.uuid4().hex,
                    "name": "exec_command", "arguments": json.dumps(args), "status": "completed"}
            events = [events[0], {"type": "response.output_item.added", "output_index": 0,
                                  "item": dict(tool, status="in_progress", arguments="")},
                      {"type": "response.output_item.done", "output_index": 0, "item": tool},
                      {"type": "response.completed", "response": {"id": rid, "status": "completed", "output": [tool]}}]
        self.reply(200, b"".join(b"event: " + e["type"].encode() + b"\ndata: " + encode(e) + b"\n\n"
                                for e in events), "text/event-stream")


def isolated_environment(root, codex, port):
    # Allowlist environment keys. In particular no API keys, auth files, MCP
    # configuration, Desktop IPC paths or inherited proxy credentials.
    env = {k: v for k, v in os.environ.items() if k.upper() in {
        "SYSTEMROOT", "WINDIR", "SYSTEMDRIVE", "COMSPEC", "PATHEXT", "PATH",
        "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE"}}
    for key in ("USERPROFILE", "HOME", "APPDATA", "LOCALAPPDATA", "CODEX_HOME", "TEMP", "TMP"):
        path = root / key
        path.mkdir()
        env[key] = str(path)
    env.update(NO_PROXY="localhost,127.0.0.1", HTTP_PROXY="http://127.0.0.1:1",
               HTTPS_PROXY="http://127.0.0.1:1", ALL_PROXY="http://127.0.0.1:1",
               OTEL_SDK_DISABLED="true", RUST_LOG="off",
               WATCHDOG_CODEX_EXE=str(codex), WATCHDOG_TEST="1")
    (root / "CODEX_HOME" / "config.toml").write_text(f'''
model = "gpt-5.4"
model_provider = "loopback"
approval_policy = "on-request"
sandbox_mode = "read-only"
check_for_update_on_startup = false
cli_auth_credentials_store = "file"
web_search = "disabled"
[analytics]
enabled = false
[feedback]
enabled = false
[features]
apps = false
[agents]
enabled = false
[model_providers.loopback]
name = "Loopback"
base_url = "http://127.0.0.1:{port}/v1"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
requires_openai_auth = false
supports_websockets = false
''', encoding="utf-8")
    return env


@contextmanager
def sandbox(exe, codex, configure=None):
    parent = Path(__file__).resolve().parent
    root = parent / ("wdlab-" + uuid.uuid4().hex[:12])
    root.mkdir()
    try:
        with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Provider) as mock:
            mock.cases, mock.lock, mock.unexpected = {}, threading.Lock(), threading.Event()
            env = isolated_environment(root, codex, mock.server_port)
            args = configure(root, env, mock.server_port) if configure else ["app-server", "--stdio"]
            threading.Thread(target=mock.serve_forever, daemon=True).start()
            try:
                with subprocess.Popen([str(exe), *args], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                      cwd=root, env=env, creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0)) as proc:
                    try:
                        yield root, mock, proc
                    finally:
                        for case in mock.cases.values():
                            case.release.set()
                        proc.stdin.close()
                        try:
                            proc.wait(timeout=8)
                        except subprocess.TimeoutExpired:
                            proc.kill()
            finally:
                mock.shutdown()
    finally:
        if root.resolve().parent == parent and not root.is_symlink():
            shutil.rmtree(root)


class Client:
    def __init__(self, proc, mock, *, send_initialized=True):
        self.proc, self.mock = proc, mock
        self.next_id = 0
        self.q = queue.Queue()
        threading.Thread(target=self.reader, daemon=True).start()
        result = self.call("initialize", {"clientInfo": {"name": "watchdog_lab", "version": "1.0"},
                                          "capabilities": {"experimentalApi": True}})
        print("App Server", result.get("userAgent", "initialized"), flush=True)
        if send_initialized:
            self.send({"method": "initialized", "params": {}})

    def reader(self):
        try:
            for line in self.proc.stdout:
                self.q.put(json.loads(line))
        finally:
            self.q.put(None)

    def send(self, body):
        self.proc.stdin.write(encode(body) + b"\n")
        self.proc.stdin.flush()

    def read(self, timeout, request_id=None):
        data = self.q.get(timeout=timeout)
        check(data is not None, "App Server exited unexpectedly")
        if "method" not in data:
            check(request_id is not None and data.get("id") == request_id, "Private RPC response leaked to client")
            check("error" not in data, f"Client RPC error: {data.get('error', {}).get('code')}")
            return data["result"]
        params = data.get("params") or {}
        case = self.mock.cases.get(params.get("threadId"))
        if "id" in data:
            check(case and case.name == "approval-manual" and data["method"] == "item/commandExecution/requestApproval"
                  and "WD-APPROVAL-PROBE" in params["command"] and case.approval_id is None,
                  "Unexpected interactive request: " + data["method"])
            case.approval_id = data["id"]
            return None
        if case and data["method"] in ("turn/started", "turn/completed", "item/started", "item/completed"):
            case.events.append((data["method"], params))
        return None

    def call(self, method, params):
        self.next_id += 1
        self.send({"method": method, "params": params, "id": self.next_id})
        deadline = time.monotonic() + 25
        while time.monotonic() < deadline:
            result = self.read(max(.01, deadline - time.monotonic()), self.next_id)
            if result is not None:
                return result
        raise TimeoutError(method)

    def wait(self, condition, seconds):
        deadline = time.monotonic() + seconds
        while not condition() and time.monotonic() < deadline:
            try:
                self.read(min(.1, max(.01, deadline - time.monotonic())))
            except queue.Empty:
                continue
        return condition()


def verify(case, retry_interval=.3):
    states = [t["status"] for t in case.completed]
    check(states == case.expected, f"{case.name}: unexpected turns {states}")
    check(case.turn == case.completed[0]["id"], f"{case.name}: wrong initial turn")
    check(len(case.calls) == len(case.expected) + int(case.name in ("approval", "approval-retry")),
          f"{case.name}: unexpected HTTP count {len(case.calls)}")
    check(not any(r.other_thread for r in case.calls), f"{case.name}: crossed sessions")
    starts = [p["turn"]["id"] for method, p in case.events if method == "turn/started"]
    check(starts == [t["id"] for t in case.completed], f"{case.name}: unexpected additional turn")
    # A retry must reach the provider with the existing prompt or compacted
    # context, without even a blank user message in the Desktop event stream.
    check(not any(r.visible_continue for r in case.calls), f"{case.name}: sent a visible continuation")
    manual = [case.turn] + ([case.manual_turn] if case.manual_turn else [])
    for event in ("item/started", "item/completed"):
        users = [p["turnId"] for m, p in case.events if m == event and p["item"]["type"] == "userMessage"]
        check(users == manual, f"{case.name}: unexpected user messages in {event}: {users}")
    compactions = {p["turnId"] for m, p in case.events
                   if m == "item/started" and p["item"]["type"] == "contextCompaction"}
    continuations = [i for i, tid in enumerate(starts) if tid not in manual and tid not in compactions]
    expected = {"upstream": [1], "stream": [1], "limit": [2], "context-limit": [2], "prev-id-400": [1],
                "goal-active": [1, 2], "persistent": [1, 2, 3, 4, 5], "compact-503": [6],
                "repeat-limit": [2, 4, 6, 8], "approval-retry": [1], "incomplete-status": [1]}.get(case.name, [])
    check(continuations == expected, f"{case.name}: unexpected continuation(s) {continuations}")
    # A tool approval adds one extra provider call inside the first turn.
    calls = [r for r in case.calls if r.mode != "approval"]
    for index in continuations:
        check(calls[index].original_prompt or calls[index].summary, f"{case.name}: lost task context")
    if case.name == "takeover":
        check(starts[1] == case.manual_turn, "Watchdog replaced the user's follow-up")
    if case.name in ("approval", "approval-retry"):
        check(case.approval_id is None and any(m == "item/completed" and p["item"]["type"] == "commandExecution"
              and p["item"]["status"] == "completed" for m, p in case.events), "Approval was not auto-accepted by Watchdog")
    if case.name in ("limit", "context-limit", "repeat-limit", "compact-503"):
        for index in continuations:
            failed, compact, resumed = starts[index-2:index+1]
            check(case.position("turn/completed", failed)
                  < case.position("item/started", compact, "contextCompaction")
                  < case.position("item/completed", compact, "contextCompaction")
                  < case.position("turn/completed", compact)
                  < case.position("turn/started", resumed), "Continuation sent before successful compaction")
            check(calls[index].summary, "Continuation missing the new context summary")
    if case.name == "failed-compact":
        for turn in starts[1:]:
            case.position("item/started", turn, "contextCompaction")
        check(not any(m == "item/completed" and p["item"]["type"] == "contextCompaction"
                      for m, p in case.events), "Unexpected compaction success")
    elapsed = [round(b.when - a.when, 3) for a, b in zip(calls, calls[1:])]
    for i, delay in enumerate(elapsed):
        if states[i] == "failed" and starts[i+1] != case.manual_turn:
            check(retry_interval - .05 <= delay < retry_interval + 2,
                  f"{case.name}: expected fixed {retry_interval}s retry interval, got {elapsed}")
    print(f"PASS {case.name:<16} turns={'/'.join(states)} HTTP={len(case.calls)} "
          f"continuations={len(continuations)} gaps(s)={elapsed}", flush=True)


def run(exe, codex):
    failed, done = "failed", "completed"
    cases = [
        Case("upstream", ["503", "ok"], [failed, done]),
        Case("limit", ["100", "compact", "ok"], [failed, done, done]),
        Case("context-limit", ["ctx_limit", "compact", "ok"], [failed, done, done]),
        Case("prev-id-400", ["prev_id", "ok"], [failed, done]),
        Case("goal-active", ["503", "prev_id", "hold"], [failed, failed, done]),
        Case("stream", ["stream", "ok"], [failed, done]),
        Case("persistent", ["503", "503", "503", "503", "503", "ok"], [failed] * 5 + [done]),
        Case("failed-compact", ["100", "401"], [failed, failed]),
        Case("compact-503", ["100", "503", "503", "503", "503", "compact", "ok"], [failed] * 5 + [done, done]),
        Case("repeat-limit", ["100", "compact"] * 4 + ["ok"], [failed, done] * 4 + [done]),
        Case("auth-401", ["401"], [failed]),
        Case("normal", ["ok"], [done]),
        Case("stopped", ["hold"], ["interrupted"]),
        Case("takeover", ["503", "ok"], [failed, done]),
        Case("approval", ["approval", "ok"], [done]),
        Case("approval-retry", ["approval", "503", "ok"], [failed, done]),
        Case("running", ["hold"], [done]),
    ]
    with sandbox(exe, codex) as (root, mock, proc):
        client = Client(proc, mock)
        for case in cases:
            thread = client.call("thread/start", {"cwd": str(root), "modelProvider": "loopback",
                                                  "model": "gpt-5.4", "ephemeral": False, "approvalsReviewer": "user",
                                                  "approvalPolicy": "on-request", "sandbox": "read-only"})["thread"]
            tid = thread["id"]
            check(tid not in mock.cases and thread["modelProvider"] == "loopback", "Incorrect thread or provider")
            mock.cases[tid] = case
            if case.name == "goal-active":
                client.call("thread/goal/set", {"threadId": tid, "origin": "user", "objective": "WD-ACTIVE-GOAL", "status": "active"})
            initial = [{"type": "text", "text": "WD-CASE-" + case.name}]
            start_params = {"threadId": tid, "input": initial}
            if case.name == "goal-active":
                start_params["turnTrigger"] = "goal"
            case.turn = client.call("turn/start", start_params)["turn"]["id"]
            if case.name == "goal-active":
                # Keep the successful request in flight while we read back the goal.
                # End the fixture explicitly so an active goal won't run forever.
                check(client.wait(lambda: len(case.calls) >= 3, 8), "Goal retries did not reach the provider")
                goal = client.call("thread/goal/get", {"threadId": tid})["goal"]
                check(goal["status"] == "active" and goal["objective"] == "WD-ACTIVE-GOAL",
                      "Conversation retried without reactivating the original goal")
                client.call("thread/goal/set", {"threadId": tid, "origin": "user", "status": "complete"})
                case.release.set()
            if case.name == "stopped":
                check(case.received.wait(5), "Provider did not receive the turn to interrupt")
                client.call("turn/interrupt", {"threadId": tid, "turnId": case.turn})
                case.release.set()
            if case.name == "takeover":
                check(client.wait(lambda: bool(case.completed), 5), "User takeover fixture never failed")
                manual = [{"type": "text", "text": "WD-MANUAL-TAKEOVER"}]
                case.manual_turn = client.call("turn/start", {"threadId": tid, "input": manual})["turn"]["id"]
            if case.name == "approval":
                check(client.wait(lambda: bool(case.completed), 12), "Auto-approved turn did not complete")
        running = cases[-1]
        check(running.received.wait(5), "Long running test did not start")
        enough = lambda: all(len(c.completed) >= len(c.expected) for c in cases[:-1])
        if not client.wait(enough, 20):
            raise TimeoutError(str({c.name: ([t["status"] for t in c.completed], len(c.calls)) for c in cases}))
        # Give stray retries time to surface after success or cancellation.
        client.wait(lambda: False, 1)
        check(not running.completed and len(running.calls) == 1, "Interference with running turn")
        running.release.set()
        check(client.wait(lambda: bool(running.completed), 5), "Long running turn did not finish")
        check(not mock.unexpected.is_set(), "Unexpected endpoint, thread or authorization header")
        for case in cases:
            verify(case)
        print(f"PASS {len(cases)} isolated threads. Verified silent retries and summary propagation.")


def binaries(description):
    parser = argparse.ArgumentParser(description=description)
    parser.add_argument("exe", type=Path, nargs="?", default=Path(__file__).resolve().parents[1] / "CodexWatchdog.exe")
    args = parser.parse_args()
    codex_path = shutil.which("codex.exe") or shutil.which("codex")
    if not codex_path or not args.exe.is_file():
        parser.error("Put codex.exe on PATH and build CodexWatchdog.exe first.")
    return args.exe.resolve(), Path(codex_path).resolve()


if __name__ == "__main__":
    run(*binaries(__doc__))
