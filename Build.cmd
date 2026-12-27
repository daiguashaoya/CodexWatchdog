@echo off
setlocal
pushd "%~dp0"
go test ./... || goto failed
go vet ./... || goto failed
go build -trimpath -ldflags "-s -w -H=windowsgui" -o CodexWatchdog.exe . || goto failed
popd
exit /b 0
:failed
popd
echo Build failed. Install Go 1.25 or newer and check the errors above.
exit /b 1
