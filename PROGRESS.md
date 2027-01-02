# 开发进度

- W9 已验收。W7、W8 的 250K 交接功能共 13 个文件已提交为 `b201103`，从 `55e83cb` 推送至 `origin/main`。推送后 `git ls-remote origin refs/heads/main`、本地 `HEAD` 和 `origin/main` 均为 `b2011030580878b876c27be243db075ba884d469`，工作区干净。此验收记录单独同步。
- 发布前复跑 `go test -count=1 ./...`、`go vet ./...`、`git diff --cached --check`、`python -B -X utf8 tests/new_thread.py` 和 `python -B -X utf8 tests/project_handoff.py` 均通过。默认退避为 5.05、5.08、10.06 秒。按 `Build.cmd` 参数重建的 `.tools/watchdog-250k-publish.exe` 与根目录 EXE 的 SHA-256 一致。
- W7 回归测试已复现。`go test -count=1 -run 'Test(RecoveryClassification|ContextLimitInDetails|Context250KHandoff|CompactionRPCRefusal)$' .` 在原版把真实错误判为 `retry`，带窗口超限标记时判为 `compact`。`python -B -X utf8 tests/project_handoff.py` 在隔离项目中观察到原版向旧会话发出第二次请求。
- `classifier.go` 识别真实 HTTP 400 `invalid_request_error` 中的 250K 提示首句。`engine.go` 和 `handoff.go` 复用 `newThread`，通知区分两种直接交接原因。项目匹配、最近请求和原链接、权限、取消及防循环规则沿用原逻辑。详见 `README.md` 和 `DECISIONS.md`。

## 验证与启用

- 本机先运行 `. .\.tools\newthread-env.ps1`，使用仓库内 Go 1.25 和 Desktop 自带 CLI。`gofmt -l` 无输出，`go test -count=1 ./...`、`go vet ./...`、`git diff --check` 通过。首次捕获格式检查输出时沙箱拒绝本地管道，获准在沙箱外重跑后通过。
- 使用真实 App Server 和本地模拟上游，`python -B -X utf8 tests/new_thread.py .tools/watchdog-250k-final.exe` 全部通过。首次 250K 交接耗时 0.44 秒，503 后遇到 250K 耗时 0.45 秒，新会话再次受限时只创建一次。默认退避实测 5.03、5.08、10.03 秒。
- `python -B -X utf8 tests/e2e.py .tools/watchdog-250k-final.exe` 的 17 个隔离会话均通过。`python -B -X utf8 tests/project_handoff.py` 在候选版和根目录版均通过两个项目的五个场景，包括有项目 ID 和缺少 ID 的 250K 交接。未对实际对话或第三方上游发起测试请求。
- 按 `Build.cmd` 的编译参数构建，根目录 `CodexWatchdog.exe` 与 `.tools/watchdog-250k-final.exe` 的 SHA-256 均为 `1A00E3BE45A8FD0E97F8DED042CD89B73C50AC287D8D90E0B38A77BA1FFE30C9`。旧版备份 `CodexWatchdog.old-before-250k-55e83cb.exe` 已核对原哈希。
- 没有待修复的测试失败。为保留在跑任务，未重启用户进程。启用新版时完全退出 Desktop 与旧托盘，再双击 `Start.cmd`。新版仅处理启动后监测到的失败。
