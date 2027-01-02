# 开发进度

- 当前任务 W6：用户要求推送当前未推送修改。已刷新远端并核实 `main` 与 `origin/main` 同为 `e77045d`，共 23 个修改/新增文件，将源码、测试、文档和已构建 EXE 一并提交；随后推送并核对远端。当前验收清单见 `TODO.md` W6。
- W6 提交前复核：`go test -count=1 ./...`、`go vet ./...`、`git diff --check`、`python -B -X utf8 tests/new_thread.py` 和 `python -B -X utf8 tests/project_handoff.py` 全部通过。默认退避实测 5.05、5.05、10.06 秒，三个项目归属场景均通过。以 `-trimpath -ldflags "-s -w -H=windowsgui"` 重新构建后，与根目录 EXE 的 SHA-256 同为 `764E827BE5C32B0D3350F92C99C6D5D7239656BBF3BA461B5D4026849672B282`。集成测试首次因 CLI 不在 PATH 而未运行，补入已安装 Desktop 的 `app/resources`（仅当前进程环境）后通过。
- 分支 `main`，起点 `e77045d`，初始工作区干净。W1–W5 均已验收，工作区未提交。关键文件为 `classifier.go`、`engine.go`、`bridge.go`、`handoff.go`、`controller_windows.go`、`tray_windows.go`。
- 隔离验证发现仅指定目录并不会让 App Server 把会话列入该项目。新版传递 `projectId`，对缺少 ID 的旧会话按唯一项目根目录匹配。`tests/project_handoff.py` 用两个项目验证两种触发方式及旧会话，检查新对话仅在目标项目中出现，原会话归属不变。移动项目时取消待交接任务，普通 Git 元数据更新不会误取消。
- 已读 `classifier.go`、`engine.go`、`bridge.go`、托盘和测试。旧版初始值为固定重试，本机已选择退避。指定会话连续 6 次收到不支持压缩的 HTTP 400，包含额外括号说明。旧版会普通重试。
- 使用项目 `.tools/go/bin/go.exe`、`.tools/go-cache` 与 `.tools/gomod-cache`。旧版 `TestRecoveryClassification`、`TestRetryModeControlFile` 和 `tests/new_thread.py` 分别复现错分、固定默认值、原会话重试。已改默认值和分类，`go test -count=1 -run 'Test(RecoveryMenu|RecoveryClassification|RetryModeControlFile|LiveRetryModeChange)' -v .` 通过，含 Win32 菜单状态。
- 用户选定新会话自动接手最近的用户请求和原会话链接，不复制整段历史。新增测试曾复现手动压缩缺少用户请求和压缩 RPC 直接拒绝后不交接，已用最近的用户消息摘要和原失败重新预检修复。`new_thread.py` 通过，覆盖压缩前输入、手动压缩、只读权限、交接内容和防循环。默认间隔实测 5.05、5.05、10.06 秒。
- `go test -count=1 ./...`、`go vet ./...`、`git diff --check`、托盘脚本语法检查均通过。`e2e.py`、`production.py`、`goal_history.py`、`stale_history.py`、`goal_resume.py`、`autocompact.py` 均通过。`backoff.py` 在本轮较早的构建上实测 5、10、30、60 秒各两次及切回 5 秒。未在用户桌面点击托盘或连接真实第三方上游。
- 根目录 `CodexWatchdog.exe` 已与 `.tools/watchdog-project-final.exe` 核对 SHA-256 一致，旧版已备份至 `CodexWatchdog.old-before-project-handoff-e77045d.exe`。已直接用根目录文件复跑 `python -B -X utf8 tests/project_handoff.py` 通过。没有未解决的测试失败。用户当前的旧进程仍在运行，待任务结束后退出 Desktop 及旧托盘，再从 `Start.cmd` 启动新版。
