# Real Windows accounts, rights and processes; run only on a disposable elevated fixture.
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'windows-non-admin.ps1')
$scratch = Join-Path $env:TEMP ('cbx-standard-test-' + [guid]::NewGuid().ToString('N'))
$beforeUsers = @(Get-LocalUser | ForEach-Object { $_.SID.Value })
$beforeTemp = @($env:TMPDIR, $env:TMP, $env:TEMP)
$group = $null
$script:denyMode = ''
$script:createdSID = ''
$script:pauseController = $false
$script:controllerWatcher = $null
function Assert-True($condition, [string]$message) { if (-not $condition) { throw $message } }
function New-LocalUser {
  param($Name, $Password, [switch]$AccountNeverExpires)
  $user = Microsoft.PowerShell.LocalAccounts\New-LocalUser -Name $Name -Password $Password -AccountNeverExpires:$AccountNeverExpires
  $script:createdSID = $user.SID.Value
  if ($script:denyMode -eq 'user') { [Crabbox.TestUserPolicy]::SetRight($user.SID.Value, 'SeDenyBatchLogonRight', $false) }
  if ($script:denyMode -eq 'group') { Add-LocalGroupMember -Group $group -Member $user }
  if ($script:pauseController) {
    $stage = Join-Path $env:ProgramData $Name
    $script:controllerWatcher = Start-Process powershell.exe -ArgumentList ('-NoProfile -NonInteractive -File "' + $scratch + '\pause-controller.ps1" -Stage "' + $stage + '" -Receipt "' + $scratch + '\paused.json" -ParentID ' + $PID) -NoNewWindow -PassThru -RedirectStandardOutput "$scratch\watcher.stdout" -RedirectStandardError "$scratch\watcher.stderr"
    $null = $script:controllerWatcher.Handle
  }
  return $user
}
try {
  New-Item -ItemType Directory -Path $scratch | Out-Null
  $vanishing = Start-Process powershell.exe -ArgumentList '-NoProfile -NonInteractive -Command Start-Sleep 30' -PassThru
  try {
    $stale = Get-CimInstance Win32_Process -Filter "ProcessId=$($vanishing.Id)"
    $vanishing.Kill(); $vanishing.WaitForExit()
    function Get-CimInstance { param($ClassName) return $stale }
    try { Assert-True (@(Get-CrabboxTestUserProcess 'S-1-0-0').Count -eq 0) 'An exited process blocked cleanup enumeration' }
    finally { Remove-Item Function:\Get-CimInstance }
  } finally { if (-not $vanishing.HasExited) { $vanishing.Kill(); $vanishing.WaitForExit() }; $vanishing.Dispose() }
  Write-Host 'PASS real vanished CIM process does not abort cleanup'
  $test = Join-Path $scratch 'test.ps1'
  Set-Content -LiteralPath $test -Encoding UTF8 -Value @'
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
if (([Security.Principal.WindowsPrincipal]::new($identity)).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'Workload is administrator' }
$denied = $false
try { [IO.File]::WriteAllText((Join-Path $PSScriptRoot 'test.controller-result'), '0') }
catch { if ($_.Exception.GetBaseException() -is [UnauthorizedAccessException]) { $denied = $true } else { throw } }
if (-not $denied) { throw 'Workload can forge the controller result' }
[Console]::Out.WriteLine('workload SID=' + $identity.User.Value)
[Console]::Error.WriteLine('workload-stderr')
exit 37
'@
  $result = Invoke-CrabboxNonAdminTest -ScriptPath $test
  Assert-True ($result.ExitCode -eq 37 -and $result.StdOut.Trim() -ceq "workload SID=$($result.SID)" -and $result.StdErr.Trim() -ceq 'workload-stderr') 'Actual workload exit, identity or captured streams incorrect'
  Assert-True (@(Compare-Object $beforeUsers @(Get-LocalUser | ForEach-Object { $_.SID.Value })).Count -eq 0) 'Successful execution left a user'
  Write-Host "PASS real standard-user PowerShell/Node preflight and workload: exit=$($result.ExitCode) stdout=$($result.StdOut.Trim()) stderr=$($result.StdErr.Trim())"
  $group = New-LocalGroup -Name ('cbxdeny' + [guid]::NewGuid().ToString('N').Substring(0, 10))
  [Crabbox.TestUserPolicy]::SetRight($group.SID.Value, 'SeDenyBatchLogonRight', $false)
  foreach ($mode in @('user', 'group')) {
    $script:denyMode = $mode
    $failure = ''
    try { Invoke-CrabboxNonAdminTest -ScriptPath $test | Out-Null } catch { $failure = $_.ToString() }
    Assert-True ($failure -like '*SeDenyBatchLogonRight applies via*' -and $failure -notlike '*cleanup failed*') "Deny $mode did not refuse cleanly: $failure"
    Assert-True ([Crabbox.TestUserPolicy]::Rights($script:createdSID) -notcontains 'SeBatchLogonRight') 'Denied identity was granted batch logon'
    Assert-True ([Crabbox.TestUserPolicy]::Rights($group.SID.Value) -contains 'SeDenyBatchLogonRight') 'Group deny policy was changed'
    if ($mode -eq 'user') { [Crabbox.TestUserPolicy]::SetRight($script:createdSID, 'SeDenyBatchLogonRight', $true) }
    Write-Host "PASS $mode deny precedes grant and task registration: $failure"
  }
  $script:denyMode = ''
  Set-Content -LiteralPath "$scratch\pause-controller.ps1" -Encoding UTF8 -Value @'
param([string]$Stage, [string]$Receipt, [int]$ParentID)
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @"
using System;
using System.ComponentModel;
using System.Diagnostics;
using System.Runtime.InteropServices;
public static class PauseTestController {
  [DllImport("kernel32.dll", SetLastError = true)] static extern IntPtr OpenThread(uint access, bool inherit, uint id);
  [DllImport("kernel32.dll", SetLastError = true)] static extern uint SuspendThread(IntPtr thread);
  [DllImport("kernel32.dll")] static extern bool CloseHandle(IntPtr handle);
  public static int Pause(int pid) {
    int count = 0;
    using (var process = Process.GetProcessById(pid)) {
      foreach (ProcessThread thread in process.Threads) {
        IntPtr handle = OpenThread(2, false, (uint)thread.Id);
        if (handle == IntPtr.Zero) { int error = Marshal.GetLastWin32Error(); if (error == 87) continue; throw new Win32Exception(error); }
        try {
          if (SuspendThread(handle) == uint.MaxValue) throw new Win32Exception(Marshal.GetLastWin32Error());
          count++;
        } finally { CloseHandle(handle); }
      }
    }
    return count;
  }
}
"@
$deadline = [DateTime]::UtcNow.AddSeconds(60)
while (-not (Test-Path "$Stage\test.controller-start")) {
  if ([DateTime]::UtcNow -ge $deadline) { throw 'Test controller did not publish startup' }
  Start-Sleep -Milliseconds 20
}
$started = Get-Content -Raw "$Stage\test.controller-start" | ConvertFrom-Json
$process = Get-CimInstance Win32_Process -Filter "ProcessId=$($started.PID)"
if (-not $process -or $process.ParentProcessId -ne $ParentID -or -not $process.CommandLine.Contains("$Stage\controller.ps1") -or -not $process.CommandLine.Contains('-Phase test')) { throw 'Refusing to pause a process outside the test controller' }
while (-not (Test-Path "$Stage\output\test.started")) {
  if ([DateTime]::UtcNow -ge $deadline) { throw 'Workload runner did not start' }
  Start-Sleep -Milliseconds 20
}
$paused = [PauseTestController]::Pause([int]$started.PID)
$pausedAt = [DateTime]::UtcNow.Ticks
while (-not (Test-Path "$Stage\output\descendant.started")) {
  if ([DateTime]::UtcNow -ge $deadline) { throw 'Workload descendant did not start' }
  Start-Sleep -Milliseconds 20
}
$descendant = [int](Get-Content -Raw "$Stage\output\descendant.started")
$child = Get-Process -Id $descendant
$null = $child.Handle
$childStartedAt = $child.StartTime.ToUniversalTime().Ticks
$nominalDeadline = [long]$started.Ticks + 2 * [TimeSpan]::TicksPerSecond
while ([DateTime]::UtcNow.Ticks -lt $nominalDeadline) { Start-Sleep -Milliseconds 10 }
$aliveAtDeadline = -not $child.HasExited -or $child.ExitTime.ToUniversalTime().Ticks -ge $nominalDeadline
$child.Dispose()
@{ Controller = $started.PID; Threads = $paused; PausedAt = $pausedAt.ToString(); Descendant = $descendant; DescendantStartedAt = $childStartedAt.ToString(); Deadline = $nominalDeadline.ToString(); AliveAtDeadline = $aliveAtDeadline } | ConvertTo-Json -Compress | Set-Content -LiteralPath $Receipt -Encoding UTF8
exit 0
'@
  $script:pauseController = $true
  Set-Content -LiteralPath $test -Encoding UTF8 -Value @'
$child = Start-Process powershell.exe -ArgumentList '-NoProfile -Command Start-Sleep 120' -PassThru
$ready = Join-Path (Get-Location).Path 'descendant.started'
[IO.File]::WriteAllText(($ready + '.tmp'), [string]$child.Id)
[IO.File]::Move(($ready + '.tmp'), $ready)
Start-Sleep 120
'@
  $failure = ''; $timeout = $null
  try { Invoke-CrabboxNonAdminTest -ScriptPath $test -TimeoutSeconds 2 | Out-Null } catch { $failure = $_.ToString(); $timeout = $_.Exception }
  Assert-True ($failure -like '*test did not complete within 2s*' -and $failure -notlike '*cleanup failed*') "Timeout did not terminate and clean up: $failure"
  Assert-True (@(Compare-Object $beforeUsers @(Get-LocalUser | ForEach-Object { $_.SID.Value })).Count -eq 0) 'Failure left a user'
  Assert-True ($script:controllerWatcher.WaitForExit(5000) -and $script:controllerWatcher.ExitCode -eq 0) ("Controller pause fixture failed: " + (Get-Content -Raw "$scratch\watcher.stderr"))
  $paused = Get-Content -Raw "$scratch\paused.json" | ConvertFrom-Json
  Assert-True ($paused.Threads -gt 0 -and $paused.Descendant -gt 0) 'The fixture did not pause a real controller and start a descendant'
  $elapsed = [double]$timeout.Data['ElapsedSeconds']
  Assert-True (-not $timeout.Data['CleanupErrors']) 'Timeout cleanup reported failures'
  Assert-True ($elapsed -ge 2 -and $elapsed -lt 3) "Two-second timeout was detected after ${elapsed}s, excluding cleanup"
  Assert-True ([long]$paused.PausedAt -lt [long]$paused.Deadline -and [long]$paused.DescendantStartedAt -lt [long]$paused.Deadline -and $paused.AliveAtDeadline) 'The controller was not paused with a live descendant at the nominal deadline'
  foreach ($id in @($paused.Controller, $paused.Descendant)) { Assert-True (-not (Get-Process -Id $id -ErrorAction SilentlyContinue)) "Owned process $id survived timeout" }
  Write-Host "PASS suspended controller cannot block timeout: detected-after=${elapsed}s threads=$($paused.Threads) controller=$($paused.Controller) descendant=$($paused.Descendant) absent"
  Write-Host "PASS timeout and descendant cleanup: $failure"
} finally {
  if ($script:controllerWatcher) {
    if (-not $script:controllerWatcher.HasExited) { $script:controllerWatcher.Kill(); Assert-True ($script:controllerWatcher.WaitForExit(5000)) 'Controller watcher did not terminate' }
    $script:controllerWatcher.Dispose()
  }
  Remove-Item Function:\New-LocalUser
  if ($script:createdSID -and [Crabbox.TestUserPolicy]::Rights($script:createdSID) -contains 'SeDenyBatchLogonRight') { [Crabbox.TestUserPolicy]::SetRight($script:createdSID, 'SeDenyBatchLogonRight', $true) }
  if ($group) {
    if ([Crabbox.TestUserPolicy]::Rights($group.SID.Value) -contains 'SeDenyBatchLogonRight') { [Crabbox.TestUserPolicy]::SetRight($group.SID.Value, 'SeDenyBatchLogonRight', $true) }
    Remove-LocalGroup -SID $group.SID
    Assert-True (-not (Get-LocalGroup -SID $group.SID -ErrorAction SilentlyContinue)) 'Deny fixture group remains'
    Assert-True ([Crabbox.TestUserPolicy]::Rights($group.SID.Value) -notcontains 'SeDenyBatchLogonRight') 'Deny fixture right remains'
  }
  if (Test-Path $scratch) { Remove-Item -LiteralPath $scratch -Recurse -Force }
  Assert-True (-not (Test-Path $scratch)) 'Harness scratch remains'
  Assert-True (($beforeTemp -join "`n") -ceq (@($env:TMPDIR, $env:TMP, $env:TEMP) -join "`n")) 'Host temp environment changed'
  Write-Host 'PASS harness cleanup and unchanged TMPDIR/TMP/TEMP'
}
