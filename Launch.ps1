# Desktop selection and process-local environment adapted from
# sybxxx/codex-auto-retry, scripts/launch-codex.ps1 (MIT).
[CmdletBinding()]
param([switch]$CheckOnly, [switch]$ConfigureWrapper, [switch]$DisableWrapper)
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
    # The normal launch keeps the bridge process-local. The tray can opt into
    # a user-wide wrapper separately with -ConfigureWrapper.
    $info.EnvironmentVariables['WATCHDOG_CODEX_EXE'] = $Files.CLI
    $info.EnvironmentVariables['WATCHDOG_STATE'] = Join-Path $env:LOCALAPPDATA 'CodexWatchdog'
    $info.EnvironmentVariables['CODEX_CLI_PATH'] = $bridge
    $info.EnvironmentVariables.Remove('WATCHDOG_TEST')
    $info.EnvironmentVariables.Remove('CODEX_APP_SERVER_WS_URL')
    return $info
}

function Publish-EnvironmentChange {
    if (!('CodexWatchdog.EnvironmentBroadcast' -as [type])) {
        Add-Type @'
using System;
using System.Runtime.InteropServices;
namespace CodexWatchdog {
public static class EnvironmentBroadcast {
    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    private static extern IntPtr SendMessageTimeout(
        IntPtr hWnd, uint msg, UIntPtr wParam, IntPtr lParam,
        uint flags, uint timeout, out UIntPtr result);
    public static void Notify() {
        IntPtr text = Marshal.StringToHGlobalUni("Environment");
        try {
            UIntPtr result;
            SendMessageTimeout(new IntPtr(0xffff), 0x001a, UIntPtr.Zero, text, 0x0002, 5000, out result);
        } finally {
            Marshal.FreeHGlobal(text);
        }
    }
}
}
'@
    }
    [CodexWatchdog.EnvironmentBroadcast]::Notify()
}

if ($ConfigureWrapper -and $DisableWrapper) { throw 'Choose only one wrapper operation.' }
if ($ConfigureWrapper -or $DisableWrapper) {
    $bridge = Join-Path $PSScriptRoot 'CodexWatchdog.exe'
    if (!(Test-Path -LiteralPath $bridge -PathType Leaf)) { throw 'Missing CodexWatchdog.exe.' }
    if ($ConfigureWrapper) {
        $files = Get-CodexDesktopFiles
        foreach ($name in @('CODEX_CLI_PATH', 'WATCHDOG_CODEX_EXE', 'WATCHDOG_STATE')) {
            $backupName = "CODEX_WATCHDOG_PREVIOUS_$name"
            if ($null -eq [Environment]::GetEnvironmentVariable($backupName, 'User')) {
                $old = [Environment]::GetEnvironmentVariable($name, 'User')
                if ($null -ne $old) {
                    [Environment]::SetEnvironmentVariable($backupName, $old, 'User')
                }
            }
        }
        [Environment]::SetEnvironmentVariable('CODEX_CLI_PATH', $bridge, 'User')
        [Environment]::SetEnvironmentVariable('WATCHDOG_CODEX_EXE', $files.CLI, 'User')
        [Environment]::SetEnvironmentVariable('WATCHDOG_STATE', (Join-Path $env:LOCALAPPDATA 'CodexWatchdog'), 'User')
        Publish-EnvironmentChange
    } else {
        $current = [Environment]::GetEnvironmentVariable('CODEX_CLI_PATH', 'User')
        if ($current -and [String]::Equals($current, $bridge, [StringComparison]::OrdinalIgnoreCase)) {
            foreach ($name in @('CODEX_CLI_PATH', 'WATCHDOG_CODEX_EXE', 'WATCHDOG_STATE')) {
                $backupName = "CODEX_WATCHDOG_PREVIOUS_$name"
                $old = [Environment]::GetEnvironmentVariable($backupName, 'User')
                [Environment]::SetEnvironmentVariable($name, $old, 'User')
                [Environment]::SetEnvironmentVariable($backupName, $null, 'User')
            }
            Publish-EnvironmentChange
        }
    }
    return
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
