# Real Windows accounts, rights and processes; run only on a disposable elevated fixture.
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'windows-non-admin.ps1')
$scratch = Join-Path $env:TEMP ('cbx-standard-test-' + [guid]::NewGuid().ToString('N'))
$beforeUsers = @(Get-LocalUser | ForEach-Object { $_.SID.Value })
$beforeTemp = @($env:TMPDIR, $env:TMP, $env:TEMP)
$group = $null
$script:denyMode = ''
$script:createdSID = ''
function Assert-True($condition, [string]$message) { if (-not $condition) { throw $message } }
function New-LocalUser {
  param($Name, $Password, [switch]$AccountNeverExpires)
  $user = Microsoft.PowerShell.LocalAccounts\New-LocalUser -Name $Name -Password $Password -AccountNeverExpires:$AccountNeverExpires
  $script:createdSID = $user.SID.Value
  if ($script:denyMode -eq 'user') { [Crabbox.TestUserPolicy]::SetRight($user.SID.Value, 'SeDenyBatchLogonRight', $false) }
  if ($script:denyMode -eq 'group') { Add-LocalGroupMember -Group $group -Member $user }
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
  # A scheduler call can block without running any PowerShell deadline checks.
  Set-Content -LiteralPath "$scratch\controller.ps1" -Encoding UTF8 -Value @'
[IO.File]::WriteAllText("$PSScriptRoot\worker.pid", [string]$PID)
[IO.File]::WriteAllText("$PSScriptRoot\test.controller-start", '')
[Threading.Thread]::Sleep(30000)
'@
  $failure = ''
  try { Invoke-CrabboxTaskController $scratch 'test' 2 } catch { $failure = $_.ToString() }
  $dispatch = [IO.File]::GetCreationTimeUtc("$scratch\test.controller-start")
  $elapsed = ([DateTime]::UtcNow - $dispatch).TotalSeconds
  $worker = [int][IO.File]::ReadAllText("$scratch\worker.pid")
  Assert-True ($failure -like '*test did not complete within 2s*' -and $elapsed -ge 2 -and $elapsed -lt 3) "Blocked controller returned after ${elapsed}s: $failure"
  Assert-True (-not (Get-Process -Id $worker -ErrorAction SilentlyContinue)) 'Blocked controller survived timeout'
  Write-Host "PASS blocked controller reaped after ${elapsed}s"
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
  function Remove-LocalUser($SID) {
    $user = Get-LocalUser -SID $SID
    $receipt = Join-Path $env:ProgramData "$($user.Name)\output\descendant.pid"
    if (Test-Path $receipt) { $script:descendant = [int][IO.File]::ReadAllText($receipt) }
    Microsoft.PowerShell.LocalAccounts\Remove-LocalUser -SID $SID
  }
  Set-Content -LiteralPath $test -Encoding UTF8 -Value @'
$child = Start-Process powershell.exe -ArgumentList '-NoProfile -Command Start-Sleep 120' -PassThru
[IO.File]::WriteAllText((Join-Path (Get-Location).Path 'descendant.pid'), [string]$child.Id)
Start-Sleep 120
'@
  $failure = ''
  try { Invoke-CrabboxNonAdminTest -ScriptPath $test -TimeoutSeconds 2 | Out-Null } catch { $failure = $_.ToString() }
  Assert-True ($failure -like '*test did not complete within 2s*' -and $failure -notlike '*cleanup failed*') "Timeout did not terminate and clean up: $failure"
  Assert-True (@(Compare-Object $beforeUsers @(Get-LocalUser | ForEach-Object { $_.SID.Value })).Count -eq 0) 'Failure left a user'
  Assert-True ($script:descendant -and -not (Get-Process -Id $script:descendant -ErrorAction SilentlyContinue)) 'Expected a started descendant to be gone after timeout'
  Write-Host "PASS timeout and descendant cleanup: $failure"
} finally {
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
