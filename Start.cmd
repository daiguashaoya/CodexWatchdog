@echo off
setlocal
if not exist "%~dp0CodexWatchdog.exe" (
  echo CodexWatchdog.exe is missing. Run Build.cmd or extract the full ZIP.
  pause
  exit /b 1
)
start "" "%~dp0CodexWatchdog.exe" launch
