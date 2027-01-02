# Desktop selection and process-local environment adapted from
# sybxxx/codex-auto-retry, scripts/launch-codex.ps1 (MIT).
[CmdletBinding()]
param([switch]$CheckOnly)
$ErrorActionPreference = 'Stop'

function Get-CodexDesktopFiles {
    $packages = @(Get-AppxPackage -Name 'OpenAI.Codex' -ErrorAction Stop)
    foreach ($package in ($packages | Sort-Object Version -Descending)) {
        $cli = Join-Path $package.InstallLocation 'app\resources\codex.exe'
        foreach ($name in @('ChatGPT.exe', 'Codex.exe')) {
            $desktop = Join-Path $package.InstallLocation ('app\' + $name)
            if ((Test-Path -LiteralPath $desktop -PathType Leaf) -and
                (Test-Path -LiteralPath $cli -PathType Leaf)) {
                return [pscustomobject]@{ Desktop=$desktop; CLI=$cli; Version=$package.Version }
            }
        }
    }
    throw 'Could not find Codex Desktop and the bundled Windows CLI.'
}

function Test-CodexDesktopRunning {
    foreach ($process in @(Get-Process -Name ChatGPT,Codex -ErrorAction SilentlyContinue)) {
        if (!$process.Path -or $process.Path -match '(?i)\\(WindowsApps\\OpenAI\.Codex_[^\\]+\\app|OpenAI\\Codex)\\(ChatGPT|Codex)\.exe$') {
            return $true
        }
    }
    return $false
}

function New-DesktopLaunchInfo($Files) {
    $bridge = Join-Path $PSScriptRoot 'CodexWatchdog.exe'
    if (!(Test-Path -LiteralPath $bridge -PathType Leaf)) { throw 'Missing CodexWatchdog.exe.' }
    $info = New-Object System.Diagnostics.ProcessStartInfo
    $info.FileName = $Files.Desktop
    $info.WorkingDirectory = Split-Path -Parent $Files.Desktop
    $info.UseShellExecute = $false
    # Only this launch inherits the bridge. Never register a global CLI path.
    $info.EnvironmentVariables['WATCHDOG_CODEX_EXE'] = $Files.CLI
    $info.EnvironmentVariables['WATCHDOG_STATE'] = Join-Path $env:LOCALAPPDATA 'CodexWatchdog'
    $info.EnvironmentVariables['CODEX_CLI_PATH'] = $bridge
    # Preserve this launch's Watchdog upstream when the paired answer adapter is enabled.
    $adapter = Join-Path $env:LOCALAPPDATA 'FeishuCodexBridge\AnswerAdapter\FeishuCodex.exe'
    if (([Environment]::GetEnvironmentVariable('CODEX_CLI_PATH','User') -eq $adapter) -and
        (Test-Path -LiteralPath $adapter -PathType Leaf)) {
        $info.EnvironmentVariables['FEISHU_CODEX_UPSTREAM'] = $bridge
        $info.EnvironmentVariables['CODEX_CLI_PATH'] = $adapter
    }
    $info.EnvironmentVariables.Remove('WATCHDOG_TEST')
    $info.EnvironmentVariables.Remove('CODEX_APP_SERVER_WS_URL')
    return $info
}

$lock = New-Object Threading.Mutex($false,'Local\CodexWatchdog.Launch.v1')
$acquired = $false
try {
    try { $acquired = $lock.WaitOne(0) } catch [Threading.AbandonedMutexException] { $acquired = $true }
    if (!$acquired) { exit 10 }
    $files = Get-CodexDesktopFiles
    $info = New-DesktopLaunchInfo $files
    $running = Test-CodexDesktopRunning
    if ($CheckOnly) {
        [pscustomobject]@{
            DesktopVersion=$files.Version
            Desktop=$files.Desktop
            RealCLI=$files.CLI
            Bridge=$info.EnvironmentVariables['CODEX_CLI_PATH']
            AlreadyRunning=$running
            UsesChildEnvironmentOnly=($info.UseShellExecute -eq $false)
        } | Format-List
        return
    }
    if ($running) { exit 10 }
    $child = [Diagnostics.Process]::Start($info)
    try {
        if ($child.WaitForExit(1000)) { throw 'Desktop exited immediately.' }
    } finally { $child.Dispose() }
} finally {
    if ($acquired) { $lock.ReleaseMutex() }
    $lock.Dispose()
}
