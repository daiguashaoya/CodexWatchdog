@echo off
setlocal
pushd "%~dp0"
set "GO=%~dp0.tools\go\bin\go.exe"
if not exist "%GO%" set "GO=go"
"%GO%" test ./... || goto failed
"%GO%" vet ./... || goto failed
"%GO%" build -trimpath -ldflags "-s -w -H=windowsgui" -o CodexWatchdog.exe . || goto failed
popd
exit /b 0
:failed
popd
echo Build failed. Install Go 1.25 or newer and check the errors above.
exit /b 1
