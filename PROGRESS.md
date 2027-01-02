# 开发进度

## 100 次 API 调用上限

- `main` 的 W14 至 W16 已验收。修复从 `e0b2b26` 快进推送到 `2593a4f`。推送后通过 `git ls-remote origin refs/heads/main` 核实远端、本地 `HEAD` 和 `origin/main` 均为 `2593a4f017635ea0da8fe3418f126b37a6fbc2b7`。根目录 EXE 与提交内的 Git 对象相同，工作区干净。验收记录单独同步。
- 现场托盘为 `newThread`。最近五次失败均为新版累计 API 调用次数上限，事件日志均显示静默重试。旧版 `TestRecoveryClassification` 将现场完整 HTTP 400 误判为 `retry`，`tests/project_handoff.py` 在新文案下向旧对话发起第二次请求。`classifier.go` 的 `callLimit` 现在允许“累计”和“调用”之间出现 API 和空白，保留托盘选择与取消、鉴权等停止条件。
- `gofmt -l` 检查改动的 Go 文件无输出，`go test -count=1 ./...`、`go vet ./...` 和 `git diff --check` 通过。接手后核对了原会话测试输出，补跑分类、详情、连续交接和静默重试后交接的 Go 测试，均通过。
- `python -B -X utf8 tests/<脚本>.py` 使用真实 App Server 与本地模拟上游。`e2e` 的 17 个隔离会话、`new_thread` 的普通故障后超限和立即超限防循环、`project_handoff` 的有无项目 ID 两种路径、`chained_handoff` 的重新打开与连续交接均通过。根目录 EXE 回放现场相同的 HTTP 400 和“继续”输入，5.22 秒后在同项目创建一个新对话并只发一条交接消息，旧会话超限后收到零次重发。未向真实对话发送请求。
- 根目录 `CodexWatchdog.exe`、`.tools/watchdog-api-calls.exe` 和独立重建的 `.tools/watchdog-api-calls-verify.exe` 的 SHA-256 均为 `AC7EEA40B2B0788B49DA6DF48BB1528E88AD11467EAC3C2998AC61CD5389A1F8`。本机 `CodexWatchdog.old-before-api-limit-e0b2b26.exe` 的 Git 对象与上版一致。原有进程启动早于此次替换，未强行重启。待当前任务结束，完全退出 Desktop 和旧托盘，再运行 `Start.cmd` 启用新版。新版仅监测启动后的新请求。

## 上次发布与回归基线

- W10 至 W13 的修复随 `d294b1f` 推送，验收记录随 `e0b2b26` 同步。已核对当时的远端引用、EXE 和工作区。
- 旧版 Go 回归测试和 `tests/chained_handoff.py` 复现跟踪丢失。仅修复重新打开的候选版可以恢复 503，随后在第二次超限时停止。`bridge.go`、`engine.go` 现在配对 `thread/resume` 应答和一次无目标同步。`handoff.go`、`engine.go` 改为每个接手对话分别判断进展。
- `python -B -X utf8 tests/chained_handoff.py` 在根目录发布版通过。普通会话重新打开两次后恢复 503，交接会话重新打开后继续工作。连续创建三个接手会话，最后一个立即超限后停止，四个会话请求数分别为 1、2、2、1。核对了项目、权限、模型、最近请求和上一会话链接。
- 并发打开与中途补充输入的新增测试先复现了通知遗漏和输入丢失，修复后与其余关键回归一起连续跑了 5 次，全部通过。每个成功的重新打开请求只匹配 2 秒内的一次无目标同步。用户主动清除、暂停和中止仍取消恢复。
- 上版通过 `e2e`、`production`、`goal_history`、`stale_history`、`goal_resume`、`backoff`、`autocompact`、`new_thread`、`project_handoff` 和 `chained_handoff`。上版 EXE 的 SHA-256 为 `28A45E3010B69B58D0A9CE3F8FB837BADF2177B3E9038BC137AB62DFA3F34594`。
