# 开发进度

- 当前在 `main`，W10 至 W13 已验收。修复提交 `d294b1f` 从 `acfaf0c` 快进推送。发布后 `git ls-remote origin refs/heads/main`、本地 `HEAD` 与 `origin/main` 一致，均为 `d294b1f6c1774e786288cc315f6e6ae2b1aadb16`。EXE 的 Git 对象与磁盘文件一致，工作区干净。本次验收记录单独同步。
- 旧版 Go 回归测试和 `tests/chained_handoff.py` 复现跟踪丢失。仅修复重新打开的候选版可以恢复 503，随后在第二次超限时停止。`bridge.go`、`engine.go` 现在配对 `thread/resume` 应答和一次无目标同步。`handoff.go`、`engine.go` 改为每个接手对话分别判断进展。
- `python -B -X utf8 tests/chained_handoff.py` 在根目录发布版通过。普通会话重新打开两次后恢复 503，交接会话重新打开后继续工作。连续创建三个接手会话，最后一个立即超限后停止，四个会话请求数分别为 1、2、2、1。核对了项目、权限、模型、最近请求和上一会话链接。
- 并发打开与中途补充输入的新增测试先复现了通知遗漏和输入丢失，修复后与其余关键回归一起连续跑了 5 次，全部通过。每个成功的重新打开请求只匹配 2 秒内的一次无目标同步；用户主动清除、暂停和中止仍取消恢复。

## 验证与启用

- 使用仓库内 Go 1.25.0 和 Desktop 自带 CLI。修改的 Go 文件 `gofmt -l` 无输出，`go test -count=1 ./...`、`go vet ./...`、`git diff --cached --check` 通过。
- `python -B -X utf8 tests/<脚本>.py` 已通过 `e2e`（17 个会话）、`production`、`goal_history`、`stale_history`、`goal_resume`、`backoff`、`autocompact`、`new_thread`、`project_handoff` 和 `chained_handoff`。默认退避实测 5.09、5.05、10.11 秒，长等待两次分别为 60.062、60.047 秒。测试使用真实 App Server 和本地模拟上游，未向真实对话发送请求。
- 按 `Build.cmd` 的参数独立重建，根目录 `CodexWatchdog.exe`、`.tools/watchdog-chain-final.exe` 与 `.tools/watchdog-chain-verify.exe` 的 SHA-256 均为 `28A45E3010B69B58D0A9CE3F8FB837BADF2177B3E9038BC137AB62DFA3F34594`。原版在本机备份为 `CodexWatchdog.old-before-chain-acfaf0c.exe`，已核对原哈希。
- 未重启用户进程。启用新版时完全退出 Desktop 和旧托盘，再双击 `Start.cmd`。新版仅处理启动后监测到的失败。
