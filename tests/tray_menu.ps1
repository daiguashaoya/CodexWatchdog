# Interactive Windows smoke test. Right-click only our disposable notification
# icon, switch retry modes and click our blank form. Restore the pointer on exit.
param([Parameter(Mandatory)][string]$TestBinary)
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName UIAutomationClient,UIAutomationTypes,System.Windows.Forms,WindowsBase
Add-Type @'
using System;
using System.Runtime.InteropServices;
public static class TrayMenuTest {
    [DllImport("user32.dll")] public static extern IntPtr SetThreadDpiAwarenessContext(IntPtr context);
    [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern IntPtr FindWindow(string cls, string title);
    [DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow();
    [DllImport("user32.dll")] static extern IntPtr WindowFromPoint(long xy);
    [DllImport("user32.dll")] static extern bool GetCursorPos(out long xy);
    public static void ClickWindow(IntPtr window, int x, int y) {
        long xy = ((long)y << 32) | (uint)x, cursor;
        if (WindowFromPoint(xy) != window) throw new Exception("Test area is obscured");
        if (!SetCursorPos(x,y) || !GetCursorPos(out cursor) || cursor != xy || WindowFromPoint(cursor) != window)
            throw new Exception("Cursor moved away from test area");
        mouse_event(0x06, 0, 0, 0, IntPtr.Zero);
    }
    [DllImport("user32.dll", CharSet=CharSet.Unicode)] static extern IntPtr FindWindowEx(IntPtr parent, IntPtr after, string cls, string title);
    [DllImport("user32.dll")] static extern IntPtr SendMessageW(IntPtr hwnd, int msg, IntPtr w, IntPtr l);
    [DllImport("user32.dll")] static extern uint GetMenuState(IntPtr menu, uint id, uint flags);
    [DllImport("user32.dll")] static extern bool GetMenuItemRect(IntPtr hwnd, IntPtr menu, uint index, out RECT rect);
    [DllImport("user32.dll")] static extern uint GetMenuItemID(IntPtr menu, int index);
    [DllImport("user32.dll")] static extern int GetMenuItemCount(IntPtr menu);
    [StructLayout(LayoutKind.Sequential)] struct RECT { public int left, top, right, bottom; }
    public static bool CheckRetryMenu(IntPtr owner, uint selected, uint limit, uint target) {
        IntPtr popup = IntPtr.Zero;
        uint tid = GetWindowThreadProcessId(owner, IntPtr.Zero);
        while ((popup = FindWindowEx(IntPtr.Zero, popup, "#32768", null)) != IntPtr.Zero) {
            if (GetWindowThreadProcessId(popup, IntPtr.Zero) != tid) continue;
            IntPtr menu = SendMessageW(popup, 0x01E1, IntPtr.Zero, IntPtr.Zero); // MN_GETHMENU
            if (menu == IntPtr.Zero) return false;
            for (uint id = 1007; id <= 1010; id++) {
                uint state = GetMenuState(menu, id, 0);
                if (state == uint.MaxValue || ((state & 8) != 0) != (id == selected || id == limit))
                    throw new Exception("Wrong selected retry strategy for item " + id);
            }
            if (target == 0) return true;
            for (int i = 0; i < GetMenuItemCount(menu); i++) {
                RECT r;
                if (GetMenuItemID(menu, i) == target && GetMenuItemRect(IntPtr.Zero, menu, (uint)i, out r)) {
                    ClickWindow(popup, (r.left + r.right)/2, (r.top + r.bottom)/2);
                    return true;
                }
            }
        }
        return false;
    }
    [DllImport("user32.dll")] public static extern bool SetCursorPos(int x, int y);
    [DllImport("user32.dll")] public static extern void mouse_event(int flags, int x, int y, int data, IntPtr extra);
    [DllImport("user32.dll")] public static extern bool PostMessage(IntPtr hwnd, int msg, IntPtr w, IntPtr l);
    [DllImport("user32.dll")] static extern uint GetWindowThreadProcessId(IntPtr hwnd, IntPtr pid);
    [DllImport("user32.dll")] static extern bool GetGUIThreadInfo(uint tid, ref GUI info);
    [StructLayout(LayoutKind.Sequential)] struct GUI {
        public int size, flags;
        public IntPtr active, focus, capture, menu, move, caret;
        public int left, top, right, bottom;
    }
    public static bool Popup(IntPtr hwnd) {
        var g = new GUI { size = Marshal.SizeOf(typeof(GUI)) };
        if (!GetGUIThreadInfo(GetWindowThreadProcessId(hwnd, IntPtr.Zero), ref g)) throw new Exception("Missing tray thread");
        return g.menu == hwnd && (g.flags & 0x10) != 0;
    }
}
'@

function Wait-ForTrayState([scriptblock]$Check, [string]$Failure) {
    for ($i = 0; $i -lt 60; $i++) {
        [System.Windows.Forms.Application]::DoEvents()
        if (& $Check) { return }
        Start-Sleep -Milliseconds 50
    }
    throw $Failure
}

function Find-TrayIcon($Container, $Suffix) {
    $elements = $Container.FindAll([System.Windows.Automation.TreeScope]::Descendants,
        [System.Windows.Automation.Condition]::TrueCondition)
    foreach ($element in $elements) {
        if ($element.Current.ClassName -like 'SystemTray.*Button*' -and
            $element.Current.Name.EndsWith($Suffix) -and !$element.Current.IsOffscreen) { return $element }
    }
}

function Invoke-TrayClick($Element, $Suffix, $Flags) {
    $rect = $Element.Current.BoundingRectangle
    $point = [System.Windows.Point]::new([Math]::Floor($rect.X + $rect.Width/2), [Math]::Floor($rect.Y + $rect.Height/2))
    if (![TrayMenuTest]::SetCursorPos($point.X, $point.Y)) { throw 'Cannot move pointer' }
    $hit = [System.Windows.Automation.AutomationElement]::FromPoint($point)
    # UI Automation can return the containing XAML island instead of its button.
    $shellClasses = 'TopLevelWindowForOverflowXamlIsland','NotifyIconOverflowWindow','Shell_TrayWnd'
    if (!$Element.Current.Name.EndsWith($Suffix) -or !$Element.Current.BoundingRectangle.Contains($point) -or
        (!$hit.Current.Name.EndsWith($Suffix) -and $hit.Current.ClassName -notin $shellClasses)) {
        throw 'Tray button moved or is obscured'
    }
    [TrayMenuTest]::mouse_event($Flags, 0, 0, 0, [IntPtr]::Zero)
}

function Find-OverflowIcon($Label) {
    $root = [System.Windows.Automation.AutomationElement]::RootElement
    foreach ($window in 'TopLevelWindowForOverflowXamlIsland', 'NotifyIconOverflowWindow') {
        $property = [System.Windows.Automation.AutomationElement]::ClassNameProperty
        $condition = [System.Windows.Automation.PropertyCondition]::new($property, $window)
        $flyout = $root.FindFirst([System.Windows.Automation.TreeScope]::Children, $condition)
        if ($flyout) { return Find-TrayIcon $flyout $Label }
    }
}

$dpi = [TrayMenuTest]::SetThreadDpiAwarenessContext([IntPtr](-4))
$cursor = [System.Windows.Forms.Cursor]::Position
$blank = New-Object System.Windows.Forms.Form
$oldFlag = $env:WATCHDOG_TRAY_MENU
try {
    $blank.FormBorderStyle = 'None'
    $blank.ShowInTaskbar = $false
    $blank.TopMost = $true
    $blank.StartPosition = 'Manual'
    $blank.SetBounds(32, 32, 96, 96)
    $blank.Show()
    $env:WATCHDOG_TRAY_MENU = '1'
    $child = Start-Process -FilePath $TestBinary -ArgumentList '-test.run=^TestTrayMenuFixture$', '-test.timeout=30s' -PassThru -WindowStyle Hidden
    $label = 'WD-Tray-' + $child.Id
    $class = 'CodexWatchdogTray-' + $child.Id
    Wait-ForTrayState { [TrayMenuTest]::FindWindow($class, $class) -ne [IntPtr]::Zero } 'Missing test owner'
    $owner = [TrayMenuTest]::FindWindow($class, $class)
    $taskbar = [System.Windows.Automation.AutomationElement]::FromHandle([TrayMenuTest]::FindWindow('Shell_TrayWnd', $null))
    Start-Sleep -Milliseconds 500
    foreach ($round in 1, 2, 3, 4, 5, 6) {
        $icon = Find-TrayIcon $taskbar $label
        if (!$icon) { $icon = Find-OverflowIcon $label }
        if (!$icon) {
            $chevron = Find-TrayIcon $taskbar 'Show hidden icons'
            if (!$chevron) { $chevron = Find-TrayIcon $taskbar '显示隐藏的图标' }
            if (!$chevron) { throw 'Cannot find the notification overflow button' }
            Invoke-TrayClick $chevron $chevron.Current.Name 0x06
            for ($wait = 0; $wait -lt 12; $wait++) { [System.Windows.Forms.Application]::DoEvents(); Start-Sleep -Milliseconds 50 }
            $icon = Find-OverflowIcon $label
        }
        if (!$icon) { throw 'Test icon not found in the notification area' }
        Invoke-TrayClick $icon $label 0x18 # right down + up
        Wait-ForTrayState { [TrayMenuTest]::Popup($owner) } 'Tray menu did not open'
        $hadForeground = [TrayMenuTest]::GetForegroundWindow() -eq $owner
        if (!$hadForeground) { throw 'Tray owner did not acquire foreground' }
        $selected = if ($round -eq 2) { 1007 } else { 1008 }
        $limit = if ($round -eq 4) { 1010 } else { 1009 }
        $target = switch ($round) { 1 { 1007 } 2 { 1008 } 3 { 1010 } 4 { 1009 } default { 0 } }
        Wait-ForTrayState { [TrayMenuTest]::CheckRetryMenu($owner, $selected, $limit, $target) } 'Missing recovery options'
        if ($target) {
            Wait-ForTrayState { ![TrayMenuTest]::Popup($owner) } 'Retry selection did not close the menu'
            Write-Output "PASS selected retry strategy $target (round $round)"
            continue
        }
        $center = $blank.PointToScreen([System.Drawing.Point]::new(45, 45))
        [TrayMenuTest]::ClickWindow($blank.Handle, $center.X, $center.Y)
        Wait-ForTrayState { ![TrayMenuTest]::Popup($owner) } 'Tray menu survived outside click'
        Write-Output "PASS tray menu opened and dismissed on outside click (round $round)"
    }
} finally {
    if ($owner) {
        [void][TrayMenuTest]::PostMessage($owner, 0x1F, 0, 0) # WM_CANCELMODE
        [void][TrayMenuTest]::PostMessage($owner, 0x10, 0, 0) # WM_CLOSE
    }
    $blank.Dispose()
    [System.Windows.Forms.Cursor]::Position = $cursor
    [void][TrayMenuTest]::SetThreadDpiAwarenessContext($dpi)
    $env:WATCHDOG_TRAY_MENU = $oldFlag
}
if (!$child.WaitForExit(5000) -or $child.ExitCode -ne 0) { throw 'Test tray did not exit cleanly' }
