# Dot-source on an elevated, disposable, non-domain Windows test machine.
if (-not ('Crabbox.TestUserPolicy' -as [type])) {
  Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Security.Principal;
namespace Crabbox {
  public static class TestUserPolicy {
    [StructLayout(LayoutKind.Sequential)]
    struct Attributes { public int Length; public IntPtr Root, Name; public uint Flags; public IntPtr Descriptor, Quality; }
    [StructLayout(LayoutKind.Sequential)]
    struct Unicode { public ushort Length, MaximumLength; public IntPtr Buffer; }
    [DllImport("advapi32.dll")] static extern uint LsaOpenPolicy(IntPtr system, ref Attributes attributes, uint access, out IntPtr policy);
    [DllImport("advapi32.dll")] static extern uint LsaEnumerateAccountRights(IntPtr policy, byte[] sid, out IntPtr rights, out uint count);
    [DllImport("advapi32.dll")] static extern uint LsaAddAccountRights(IntPtr policy, byte[] sid, Unicode[] rights, uint count);
    [DllImport("advapi32.dll")] static extern uint LsaRemoveAccountRights(IntPtr policy, byte[] sid, [MarshalAs(UnmanagedType.U1)] bool all, Unicode[] rights, uint count);
    [DllImport("advapi32.dll")] static extern uint LsaNtStatusToWinError(uint status);
    [DllImport("advapi32.dll")] static extern uint LsaClose(IntPtr policy);
    [DllImport("advapi32.dll")] static extern uint LsaFreeMemory(IntPtr memory);
    [DllImport("advapi32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    static extern bool LogonUser(string user, string domain, string password, int type, int provider, out IntPtr token);
    [DllImport("kernel32.dll")] static extern bool CloseHandle(IntPtr handle);
    static void Check(uint status) {
      if (status != 0) { int code = (int)LsaNtStatusToWinError(status); throw new Win32Exception(code, "LSA error " + code + ": " + new Win32Exception(code).Message); }
    }
    static IntPtr Open(uint access) {
      var attributes = new Attributes(); attributes.Length = Marshal.SizeOf(attributes);
      IntPtr policy; Check(LsaOpenPolicy(IntPtr.Zero, ref attributes, access, out policy)); return policy;
    }
    static byte[] Sid(string value) {
      var sid = new SecurityIdentifier(value); var bytes = new byte[sid.BinaryLength]; sid.GetBinaryForm(bytes, 0); return bytes;
    }
    public static string[] Rights(string sid) {
      IntPtr policy = Open(0x800), buffer = IntPtr.Zero;
      try {
        uint count; uint status = LsaEnumerateAccountRights(policy, Sid(sid), out buffer, out count);
        if (status == 0xC0000034) return new string[0];
        Check(status); var result = new string[count];
        for (int i = 0; i < count; i++) {
          var right = (Unicode)Marshal.PtrToStructure(IntPtr.Add(buffer, i * Marshal.SizeOf(typeof(Unicode))), typeof(Unicode));
          result[i] = Marshal.PtrToStringUni(right.Buffer, right.Length / 2);
        }
        return result;
      } finally { if (buffer != IntPtr.Zero) LsaFreeMemory(buffer); LsaClose(policy); }
    }
    public static void SetRight(string sid, string right, bool remove) {
      IntPtr policy = Open(remove ? 0x800u : 0x810u), buffer = Marshal.StringToHGlobalUni(right);
      try {
        var rights = new[] { new Unicode { Buffer = buffer, Length = (ushort)(right.Length * 2), MaximumLength = (ushort)((right.Length + 1) * 2) } };
        Check(remove ? LsaRemoveAccountRights(policy, Sid(sid), false, rights, 1) : LsaAddAccountRights(policy, Sid(sid), rights, 1));
      } finally { Marshal.FreeHGlobal(buffer); LsaClose(policy); }
    }
    public static void CheckLogon(string user, string password, string sid) {
      IntPtr token;
      if (!LogonUser(user, Environment.MachineName, password, 4, 0, out token)) {
        int code = Marshal.GetLastWin32Error(); throw new Win32Exception(code, "Batch logon failed: Win32 " + code + " (0x" + (0x80070000u | (uint)code).ToString("X8") + "): " + new Win32Exception(code).Message);
      }
      try {
        using (var identity = new WindowsIdentity(token)) {
          if (identity.User.Value != sid) throw new InvalidOperationException("Unexpected batch-logon identity");
          foreach (var group in identity.Groups) {
            if (group.Value == "S-1-5-32-544") throw new InvalidOperationException("Test identity belongs to Administrators");
          }
        }
      } finally { CloseHandle(token); }
    }
  }
}
'@
}

function Get-CrabboxTestUserProcess([string]$SID) {
  foreach ($process in Get-CimInstance Win32_Process) {
    try {
      if ((Invoke-CimMethod -InputObject $process -MethodName GetOwnerSid -ErrorAction Stop).Sid -eq $SID) { $process }
    } catch {
      if ($_.Exception -isnot [Microsoft.Management.Infrastructure.CimException] -or $_.Exception.NativeErrorCode -ne [Microsoft.Management.Infrastructure.NativeErrorCode]::NotFound) { throw }
    }
  }
}

function Invoke-CrabboxNonAdminTest {
  [CmdletBinding()]
  param(
    [Parameter(Mandatory = $true)][string]$ScriptPath,
    [ValidateRange(1, 3600)][int]$TimeoutSeconds = 600
  )
  $ErrorActionPreference = 'Stop'
  $principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
  if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'Test-user setup requires elevation on a disposable Windows machine' }
  if ((Get-CimInstance Win32_ComputerSystem).PartOfDomain) { throw 'Test-user setup refuses domain-managed machines; use a disposable standalone fixture' }
  $source = Get-Content -Raw -LiteralPath $ScriptPath
  $node = (Get-Command node.exe -CommandType Application).Source
  $shell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
  $name = 'cbxt' + [guid]::NewGuid().ToString('N').Substring(0, 12)
  $stage = Join-Path $env:ProgramData $name
  $user = $null; $granted = $false; $failure = $null
  $controller = $null; $controllerPrepared = $false; $controllerCleanupError = $cancellationError = $null
  $controllerPath = Join-Path $stage 'controller.ps1'
  $script:diagnosticMonitors = @()
  $bytes = New-Object byte[] 32
  $rng = [Security.Cryptography.RandomNumberGenerator]::Create()
  try { $rng.GetBytes($bytes) } finally { $rng.Dispose() }
  $password = 'Aa1!' + [Convert]::ToBase64String($bytes)
  $since = Get-Date
  try {
    $user = New-LocalUser -Name $name -Password (ConvertTo-SecureString $password -AsPlainText -Force) -AccountNeverExpires
    Add-LocalGroupMember -SID 'S-1-5-32-545' -Member $user
    $sid = $user.SID.Value
    # Include implicit local batch-logon groups as well as indirect local memberships.
    $sids = @($sid, 'S-1-1-0', 'S-1-2-0', 'S-1-5-3', 'S-1-5-11', 'S-1-5-15', 'S-1-5-113', 'S-1-5-64-10')
    $groups = @(Get-LocalGroup | ForEach-Object {
      @{ SID = $_.SID.Value; Members = @(Get-LocalGroupMember -SID $_.SID | ForEach-Object { $_.SID.Value }) }
    })
    do {
      $added = $false
      foreach ($group in $groups) {
        if ($sids -notcontains $group.SID -and @($group.Members | Where-Object { $sids -contains $_ }).Count) {
          $sids += $group.SID; $added = $true
        }
      }
    } while ($added)
    Write-Host "Test identity SID=$sid groups=$($sids -join ',')"
    if ($sids -contains 'S-1-5-32-544') { throw 'Test identity belongs to Administrators' }
    foreach ($member in $sids) {
      if ([Crabbox.TestUserPolicy]::Rights($member) -contains 'SeDenyBatchLogonRight') { throw "SeDenyBatchLogonRight applies via $member; policy unchanged" }
    }
    if ([Crabbox.TestUserPolicy]::Rights($sid) -notcontains 'SeBatchLogonRight') {
      [Crabbox.TestUserPolicy]::SetRight($sid, 'SeBatchLogonRight', $false)
      $granted = $true
    }
    [Crabbox.TestUserPolicy]::CheckLogon($name, $password, $sid)
    $acl = New-Object Security.AccessControl.DirectorySecurity
    $acl.SetAccessRuleProtection($true, $false)
    foreach ($owner in @('S-1-5-18', 'S-1-5-32-544', $sid)) {
      $rights = if ($owner -eq $sid) { 'ReadAndExecute' } else { 'FullControl' }
      $acl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new([Security.Principal.SecurityIdentifier]::new($owner), $rights, 'ContainerInherit,ObjectInherit', 'None', 'Allow'))
    }
    $dir = [IO.DirectoryInfo]::new($stage)
    if ($PSVersionTable.PSEdition -eq 'Desktop') { $dir.Create($acl) } else { [IO.FileSystemAclExtensions]::Create($dir, $acl) }
    $output = Join-Path $stage 'output'
    New-Item -ItemType Directory -Path $output | Out-Null
    $outputAcl = Get-Acl -LiteralPath $output
    $outputAcl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new($user.SID, 'Modify', 'ContainerInherit,ObjectInherit', 'None', 'Allow'))
    Set-Acl -LiteralPath $output -AclObject $outputAcl
    [IO.File]::WriteAllText((Join-Path $stage 'test.ps1'), $source, [Text.UTF8Encoding]::new($true))
    $probe = @'
$ErrorActionPreference = 'Stop'
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$admin = ([Security.Principal.WindowsPrincipal]::new($identity)).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if ($identity.User.Value -ne '__SID__' -or $admin) { throw 'Unexpected preflight identity or administrator token' }
[IO.File]::WriteAllText('node.launch-ticks', [DateTime]::UtcNow.Ticks.ToString())
$node = Start-Process -FilePath '__NODE__' -ArgumentList '-e "process.stdout.write(''node-stdout'');process.stderr.write(''node-stderr'');process.exit(23)"' -NoNewWindow -PassThru -Wait -RedirectStandardOutput node.stdout -RedirectStandardError node.stderr
[IO.File]::WriteAllText('node.exit-ticks', [DateTime]::UtcNow.Ticks.ToString())
if ($node.ExitCode -ne 23 -or (Get-Content -Raw node.stdout) -cne 'node-stdout' -or (Get-Content -Raw node.stderr) -cne 'node-stderr') { throw "Node preflight failed: exit=$($node.ExitCode)" }
[Console]::Out.WriteLine("powershell SID=$($identity.User.Value) admin=$admin node-exit=$($node.ExitCode)")
[Console]::Error.WriteLine('powershell-stderr')
exit 31
'@
    $probe = $probe.Replace('__SID__', $sid).Replace('__NODE__', $node.Replace("'", "''"))
    [IO.File]::WriteAllText((Join-Path $stage 'preflight.ps1'), $probe, [Text.UTF8Encoding]::new($true))
    $runner = @'
param([string]$Phase)
$ErrorActionPreference = 'Stop'
try {
  $started = Get-Content -Raw -LiteralPath "$PSScriptRoot\$Phase.controller-start" | ConvertFrom-Json
  $budget = if ($Phase -eq 'preflight') { 30 } else { __TIMEOUT__ }
  $deadline = [DateTime]::new([long]$started.Ticks, [DateTimeKind]::Utc).AddSeconds($budget)
  if ((Test-Path "$PSScriptRoot\cancelled") -or [DateTime]::UtcNow -ge $deadline) { throw 'Test phase admission expired or was cancelled' }
  [IO.File]::WriteAllText("$PSScriptRoot\output\$Phase.started", [Security.Principal.WindowsIdentity]::GetCurrent().User.Value)
  if ((Test-Path "$PSScriptRoot\cancelled") -or [DateTime]::UtcNow -ge $deadline) { throw 'Test phase admission expired or was cancelled' }
  [IO.File]::WriteAllText("$PSScriptRoot\output\$Phase.launch-ticks", [DateTime]::UtcNow.Ticks.ToString())
  $child = Start-Process -FilePath '__SHELL__' -ArgumentList ('-NoProfile -NonInteractive -File "' + $PSScriptRoot + '\' + $Phase + '.ps1"') -WorkingDirectory "$PSScriptRoot\output" -NoNewWindow -PassThru -Wait -RedirectStandardOutput "$PSScriptRoot\output\$Phase.stdout" -RedirectStandardError "$PSScriptRoot\output\$Phase.stderr"
  [IO.File]::WriteAllText("$PSScriptRoot\output\$Phase.exit-ticks", [DateTime]::UtcNow.Ticks.ToString())
  exit $child.ExitCode
} catch { [IO.File]::WriteAllText("$PSScriptRoot\output\$Phase.start-error", $_.ToString()); exit 1 }
'@
    [IO.File]::WriteAllText((Join-Path $stage 'runner.ps1'), $runner.Replace('__SHELL__', $shell.Replace("'", "''")).Replace('__TIMEOUT__', [string]$TimeoutSeconds), [Text.UTF8Encoding]::new($true))
    $controllerSource = @'
param([string]$TaskName, [ValidateSet('preflight', 'test', 'diagnostics', 'cleanup')][string]$Phase, [int]$TimeoutSeconds, [long]$SinceTicks)
$ErrorActionPreference = 'Stop'
$service = $folder = $definition = $action = $task = $instance = $null
$exitCode = 0
function Mark([string]$Operation) {
  $value=@{utc=[DateTime]::UtcNow.ToString('o');operation=$Operation;pid=$PID;task=$TaskName;phase=$Phase}|ConvertTo-Json -Compress
  [IO.File]::WriteAllText("$PSScriptRoot\$Phase.diagnostic.json", $value)
  [Console]::Out.WriteLine($value); [Console]::Out.Flush()
}
Mark 'controller.enter'
try {
  if ($Phase -eq 'diagnostics') {
    $since = [DateTime]::new($SinceTicks, [DateTimeKind]::Utc)
    try {
      Get-WinEvent -FilterHashtable @{ LogName = 'Microsoft-Windows-TaskScheduler/Operational'; StartTime = $since; Id = @(101, 104, 203) } -ErrorAction Stop |
        Where-Object { $_.Message -like "*$TaskName*" } | ForEach-Object { Write-Warning "Task Scheduler event $($_.Id): $($_.Message)" }
    } catch { Write-Warning "Task Scheduler diagnostics unavailable: $($_.Exception.Message)" }
  } elseif ($Phase -eq 'cleanup' -and $env:CRABBOX_DIAGNOSTIC_CLEANUP -eq 'com') {
    Mark 'cleanup.connect.begin'
    $service=New-Object -ComObject 'Schedule.Service'; $service.Connect(); $folder=$service.GetFolder('\')
    Mark 'cleanup.get.begin'
    try { $task=$folder.GetTask($TaskName) } catch {
      $native=$_.Exception; while ($native.InnerException) { $native=$native.InnerException }
      if ($native.HResult -ne -2147024894) { throw }
    }
    if ($task) {
      Mark 'cleanup.disable.begin'; $task.Enabled=$false; Mark 'cleanup.disable.returned'
      Mark 'cleanup.stop.begin'; $task.Stop(0); Mark 'cleanup.stop.returned'
      Mark 'cleanup.delete.begin'; $folder.DeleteTask($TaskName,0); Mark 'cleanup.delete.returned'
    }
    $remaining=$null
    try { $remaining=$folder.GetTask($TaskName) } catch {
      $native=$_.Exception; while ($native.InnerException) { $native=$native.InnerException }
      if ($native.HResult -ne -2147024894) { throw }
    }
    if ($remaining) { [void][Runtime.InteropServices.Marshal]::FinalReleaseComObject($remaining); throw 'Test task remains' }
    [IO.File]::WriteAllText("$PSScriptRoot\cleanup.controller-result", '0')
  } elseif ($Phase -eq 'cleanup') {
    Mark 'cleanup.get.begin'
    if (Get-ScheduledTask -TaskPath '\' | Where-Object TaskName -eq $TaskName) {
      Mark 'cleanup.get.returned'
      Mark 'cleanup.disable.begin'
      Disable-ScheduledTask -TaskName $TaskName | Out-Null
      Mark 'cleanup.disable.returned'
      Mark 'cleanup.stop.begin'
      Stop-ScheduledTask -TaskName $TaskName
      Mark 'cleanup.stop.returned'
      Mark 'cleanup.unregister.begin'
      Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
      Mark 'cleanup.unregister.returned'
    }
    Mark 'cleanup.get.begin'
    if (Get-ScheduledTask -TaskPath '\' | Where-Object TaskName -eq $TaskName) { throw 'Test task remains' }
    [IO.File]::WriteAllText("$PSScriptRoot\cleanup.controller-result", '0')
  } else {
    $inputReader = [IO.StreamReader]::new([Console]::OpenStandardInput(), [Text.Encoding]::UTF8, $true)
    try { Mark 'input.begin'; $password = $inputReader.ReadLine(); Mark 'input.returned' } finally { $inputReader.Dispose() }
    $shell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $service = New-Object -ComObject 'Schedule.Service'
    Mark 'connect.begin'; $service.Connect(); Mark 'connect.returned'
    Mark 'folder.begin'; $folder = $service.GetFolder('\'); Mark 'folder.returned'
    Mark 'definition.begin'; $definition = $service.NewTask(0); Mark 'definition.returned'
    $definition.Principal.UserId = "$env:COMPUTERNAME\$TaskName"
    $definition.Principal.LogonType = 1
    $definition.Principal.RunLevel = 0
    $definition.Settings.ExecutionTimeLimit = 'PT' + ($TimeoutSeconds + 60) + 'S'
    $definition.Settings.AllowDemandStart = $true
    $action = $definition.Actions.Create(0)
    $action.Path = $shell
    $action.Arguments = '-NoProfile -NonInteractive -File "' + $PSScriptRoot + '\runner.ps1" ' + $Phase
    $action.WorkingDirectory = "$PSScriptRoot\output"
    Mark 'register.begin'
    $task = $folder.RegisterTaskDefinition($TaskName, $definition, 6, "$env:COMPUTERNAME\$TaskName", $password, 1)
    $password = $null
    Mark 'register.returned'
    $started = @{ Ticks = ([DateTime]::UtcNow.Ticks).ToString(); PID = $PID } | ConvertTo-Json -Compress
    [IO.File]::WriteAllText("$PSScriptRoot\$Phase.controller-start.tmp", $started)
    [IO.File]::Move("$PSScriptRoot\$Phase.controller-start.tmp", "$PSScriptRoot\$Phase.controller-start")
    Mark 'run.begin'; $instance = $task.Run($null); Mark 'run.returned'
    do {
      Start-Sleep -Milliseconds 200
      try { Mark 'refresh.begin'; $instance.Refresh(); Mark 'refresh.returned'; Mark 'state.begin'; $state = $instance.State; Mark 'state.returned' } catch {
        $native = $_.Exception
        while ($native.InnerException) { $native = $native.InnerException }
        if ($native.HResult -ne -2147216629) { throw }
        $state = 0
      }
      Mark 'result.begin'; $code = [int]$task.LastTaskResult; Mark ('result.returned.'+$code)
      if ($state -notin @(2, 4) -and $code -ne 0x41303) { break }
    } while ($true)
    [IO.File]::WriteAllText("$PSScriptRoot\$Phase.controller-result", [string]$code)
  }
} catch {
  [IO.File]::WriteAllText("$PSScriptRoot\$Phase.controller-error", $_.ToString(), [Text.UTF8Encoding]::new($true))
  $exitCode = 1
  Mark 'controller.failed'
} finally {
  foreach ($com in @($instance, $task, $action, $definition, $folder, $service)) {
    if ($com) { Mark 'release.begin'; [void][Runtime.InteropServices.Marshal]::FinalReleaseComObject($com) }
  }
}
exit $exitCode
'@
    [IO.File]::WriteAllText($controllerPath, $controllerSource, [Text.UTF8Encoding]::new($true))
    $stopController = {
      param($Process)
      try {
        if (-not $Process.HasExited) {
          try { $Process.Kill() } catch { if (-not $Process.HasExited) { throw } }
          if (-not $Process.WaitForExit(5000)) { throw 'Test controller did not terminate' }
        }
      } finally { $Process.Dispose() }
    }
    $startController = {
      param([string]$Phase)
      $process = [Diagnostics.Process]::new()
      $process.StartInfo.FileName = $shell
      $process.StartInfo.Arguments = '-NoProfile -NonInteractive -File "' + $controllerPath + '" -TaskName ' + $name + ' -Phase ' + $Phase + ' -TimeoutSeconds ' + $TimeoutSeconds + ' -SinceTicks ' + $since.ToUniversalTime().Ticks
      $process.StartInfo.WorkingDirectory = $stage
      $process.StartInfo.UseShellExecute = $false
      $process.StartInfo.CreateNoWindow = $true
      $process.StartInfo.RedirectStandardInput = $true
      $launched = $false
      try {
        $launched = $process.Start()
        if (-not $launched) { throw 'Test controller did not start' }
        if ($Phase -in @('preflight', 'test')) { $process.StandardInput.WriteLine($password) }
        $process.StandardInput.Close()
        $trace = Join-Path $env:CRABBOX_NON_ADMIN_DIAGNOSTICS ($name + '.' + $Phase)
        @{pid=$process.Id;parent=$PID;name=$name;sid=$sid;stage=$stage;phase=$Phase;utc=[DateTime]::UtcNow.ToString('o')} | ConvertTo-Json -Compress | Set-Content -LiteralPath ($trace+'.json') -Encoding UTF8
        $monitor = Start-Process -FilePath $shell -ArgumentList ('-NoProfile -NonInteractive -File "' + $PSScriptRoot + '\observe-nonadmin-startup.ps1" -StatePath "' + $trace + '.json"') -PassThru -NoNewWindow -RedirectStandardOutput ($trace+'.monitor.jsonl') -RedirectStandardError ($trace+'.monitor.stderr')
        $script:diagnosticMonitors += [pscustomobject]@{Process=$monitor;Trace=$trace}
        return $process
      } catch {
        $startFailure = $_
        try { if ($launched) { & $stopController $process } else { $process.Dispose() } }
        catch { throw "Controller launch cleanup failed: $_; original failure: $startFailure" }
        throw $startFailure
      }
    }
    $controllerPrepared = $true
    foreach ($phase in @('preflight', 'test')) {
      $controller = & $startController $phase
      $budget = if ($phase -eq 'preflight') { 30 } else { $TimeoutSeconds }
      $startupDeadline = [DateTime]::UtcNow.AddSeconds(30)
      $deadline = $null; $runAt = $null
      while (-not $controller.HasExited) {
        if (-not $deadline -and (Test-Path "$stage\$phase.controller-start")) {
          $started = Get-Content -Raw -LiteralPath "$stage\$phase.controller-start" | ConvertFrom-Json
          if ([int]$started.PID -ne $controller.Id) { throw 'Unexpected test controller receipt' }
          $runAt = [DateTime]::new([long]$started.Ticks, [DateTimeKind]::Utc)
          $deadline = $runAt.AddSeconds($budget)
          $startupDeadline = $runAt.AddSeconds(30)
        }
        if ([DateTime]::UtcNow -ge $startupDeadline -and (-not $deadline -or -not (Test-Path "$output\$phase.started"))) { throw "$phase task failed to start; controller=$($controller.Id), task=$name" }
        $now = [DateTime]::UtcNow
        if ($deadline -and $now -ge $deadline) {
          $timeoutError = [System.Management.Automation.RuntimeException]::new("$phase did not complete within ${budget}s; controller=$($controller.Id), task=$name")
          $timeoutError.Data['ElapsedSeconds'] = ($now - $runAt).TotalSeconds
          $timeoutError.Data['TimedOutUtcTicks'] = $now.Ticks
          throw $timeoutError
        }
        Start-Sleep -Milliseconds 200
      }
      if (Test-Path "$stage\$phase.controller-error") { throw (Get-Content -Raw -LiteralPath "$stage\$phase.controller-error") }
      if ($controller.ExitCode -ne 0) { throw "$phase controller failed: exit=$($controller.ExitCode)" }
      $code = [int](Get-Content -Raw -LiteralPath "$stage\$phase.controller-result")
      $controller.Dispose(); $controller = $null
      $stdout = if (Test-Path "$output\$phase.stdout") { Get-Content -Raw -LiteralPath "$output\$phase.stdout" } else { '' }
      $stderr = if (Test-Path "$output\$phase.stderr") { Get-Content -Raw -LiteralPath "$output\$phase.stderr" } else { '' }
      if (Test-Path "$output\$phase.start-error") { throw (Get-Content -Raw "$output\$phase.start-error") }
      if ($phase -eq 'preflight') {
        if ($code -ne 31 -or $stdout -notlike "*SID=$sid admin=False node-exit=23*" -or $stderr.Trim() -cne 'powershell-stderr') { throw "Preflight failed: task exit=$code stdout=$stdout stderr=$stderr" }
        Write-Host "Preflight passed: $($stdout.Trim()); PowerShell exit=31; stdout/stderr verified"
      } else {
        if (-not (Test-Path "$output\test.stdout") -or -not (Test-Path "$output\test.stderr")) { throw "Test did not start: LastTaskResult=$code" }
        $result = [pscustomobject]@{ ExitCode = $code; StdOut = $stdout; StdErr = $stderr; SID = $sid }
      }
    }
  } catch {
    $failure = $_
    if ($controllerPrepared) {
      try { [IO.File]::WriteAllText("$stage\cancelled", 'cancelled') } catch { $cancellationError = $_.ToString() }
    }
    if ($controller) {
      try { & $stopController $controller } catch { $controllerCleanupError = $_.ToString() }
      $controller = $null
    }
    throw $failure
  } finally {
    $cleanupErrors = @()
    if ($controllerCleanupError) { $cleanupErrors += $controllerCleanupError }
    if ($cancellationError) { $cleanupErrors += $cancellationError }
    if ($controller) {
      try { & $stopController $controller } catch { $cleanupErrors += $_.ToString() }
    }
    if ($controllerPrepared) {
      $cleanupController = $null
      try {
        $cleanupController = & $startController 'cleanup'
        if (-not $cleanupController.WaitForExit(5000)) { throw 'Task cleanup did not complete within 5s' }
        if (Test-Path "$stage\cleanup.controller-error") { throw (Get-Content -Raw -LiteralPath "$stage\cleanup.controller-error") }
        if ($cleanupController.ExitCode -ne 0 -or -not (Test-Path "$stage\cleanup.controller-result")) { throw "Task cleanup controller failed: exit=$($cleanupController.ExitCode)" }
      } catch { $cleanupErrors += $_.ToString() }
      finally {
        if ($cleanupController) {
          try { & $stopController $cleanupController } catch { $cleanupErrors += $_.ToString() }
        }
      }
    }
    if ($user) {
      try {
        Disable-LocalUser -SID $user.SID
        $processes = @(Get-CrabboxTestUserProcess $user.SID.Value)
        foreach ($process in $processes) {
          $running = Get-Process -Id $process.ProcessId -ErrorAction SilentlyContinue
          if ($running) { $running.Kill(); if (-not $running.WaitForExit(5000)) { throw 'Test-user process did not terminate' } }
        }
        if (@(Get-CrabboxTestUserProcess $user.SID.Value).Count) { throw 'Test-user processes remain' }
      } catch { $cleanupErrors += $_.ToString() }
      try {
        if ($granted) { [Crabbox.TestUserPolicy]::SetRight($user.SID.Value, 'SeBatchLogonRight', $true) }
        if ([Crabbox.TestUserPolicy]::Rights($user.SID.Value) -contains 'SeBatchLogonRight') { throw 'Test-user batch right remains' }
      } catch { $cleanupErrors += $_.ToString() }
      try { Remove-LocalUser -SID $user.SID } catch { $cleanupErrors += $_.ToString() }

    }
    if ($failure -and $controllerPrepared) {
      $diagnosticController = $null
      try {
        $diagnosticController = & $startController 'diagnostics'
        if (-not $diagnosticController.WaitForExit(3000)) { Write-Warning 'Task Scheduler diagnostics did not complete within 3s' }
        elseif ($diagnosticController.ExitCode -ne 0) { Write-Warning "Task Scheduler diagnostics failed: exit=$($diagnosticController.ExitCode)" }
      } catch { Write-Warning "Task Scheduler diagnostics unavailable: $($_.Exception.Message)" }
      finally {
        if ($diagnosticController) {
          try { & $stopController $diagnosticController } catch { $cleanupErrors += $_.ToString() }
        }
      }
    }
    foreach ($monitor in $script:diagnosticMonitors) {
      [IO.File]::WriteAllText(($monitor.Trace+'.json.done'), 'done')
      if (-not $monitor.Process.WaitForExit(1000)) { $monitor.Process.Kill(); [void]$monitor.Process.WaitForExit(5000) }
      $monitor.Process.Dispose()
    }
    try { if (Test-Path -LiteralPath $stage) { Remove-Item -LiteralPath $stage -Recurse -Force } } catch { $cleanupErrors += $_.ToString() }
    try {
      if ((Test-Path -LiteralPath $stage) -or (Get-LocalUser | Where-Object Name -eq $name)) { $cleanupErrors += 'Test task, scratch or user remains' }
    } catch { $cleanupErrors += $_.ToString() }
    if ($cleanupErrors.Count) {
      if ($failure) {
        $failure.Exception.Data['CleanupErrors'] = [string[]]$cleanupErrors
        $failure.ErrorDetails = [System.Management.Automation.ErrorDetails]::new("$failure; Test-user cleanup failed: $($cleanupErrors -join '; ')")
        throw $failure
      }
      throw "Test-user cleanup failed: $($cleanupErrors -join '; ')"
    }
    Write-Host "Cleanup verified: $name user, task, processes, batch right and scratch absent; release the disposable lease to remove Windows-managed profile state"
  }
  return $result
}
