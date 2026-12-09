param([string]$StatePath, [switch]$VerifyStackCapture)
$ErrorActionPreference = 'Stop'
function Save-OwnedStack([int]$ProcessID, [string]$Destination) {
  $debugger=$env:CRABBOX_DIAGNOSTIC_CDB
  if (-not $debugger) { return }
  $scratch=Join-Path $env:TEMP ('cbx-stack-'+[guid]::NewGuid().ToString('N'))
  New-Item -ItemType Directory -Path $scratch | Out-Null
  $p=$null
  try {
    $args='-pvr -noshell -nosqm -sins -p '+$ProcessID+' -c "~* k 12; qd"'
    $p=Start-Process -FilePath $debugger -ArgumentList $args -WorkingDirectory $scratch -NoNewWindow -PassThru -RedirectStandardOutput "$scratch\stdout" -RedirectStandardError "$scratch\stderr"
    if (-not $p.WaitForExit(5000)) { $p.Kill(); [void]$p.WaitForExit(5000) }
    $lines=@(Get-Content "$scratch\stdout" -ErrorAction SilentlyContinue | Where-Object { $_ -match '^\s*(?:[0-9a-f]{1,2}\s+)?[0-9a-f`]+\s+[0-9a-f`]+\s+\S+(?:!|\+0x)' -or $_ -match '^\s*\d+\s+Id:' } | Select-Object -First 240)
    [IO.File]::WriteAllLines($Destination, @('Stack-only non-suspending capture UTC='+[DateTime]::UtcNow.ToString('o')+' pid='+$ProcessID+' frames='+$lines.Count)+$lines)
  } finally {
    if ($p) { if (-not $p.HasExited) { $p.Kill(); [void]$p.WaitForExit(5000) }; $p.Dispose() }
    Remove-Item -LiteralPath $scratch -Recurse -Force -ErrorAction SilentlyContinue
  }
}
function Save-NonAdminOutput([string]$Stage, [string]$Destination) {
  if (-not (Test-Path "$Stage\output")) { return }
  New-Item -ItemType Directory -Path $Destination -Force | Out-Null
  foreach ($file in Get-ChildItem "$Stage\output" -File) {
    if ($file.Name -notmatch '^(preflight|test|node)\.(started|stdout|stderr|start-error|launch-ticks|exit-ticks|trace\.jsonl)$') { continue }
    try {
      $value = [IO.File]::ReadAllText($file.FullName)
      if ($value.Length -gt 8192) { $value = $value.Substring($value.Length - 8192) }
      [IO.File]::WriteAllText((Join-Path $Destination $file.Name), $value)
    } catch { }
  }
}
function Get-OwnedProcessSnapshot([int]$ProcessID) {
  $p=Get-Process -Id $ProcessID -ErrorAction SilentlyContinue
  if (-not $p) { return @{pid=$ProcessID;exited=$true} }
  $threads=@()
  foreach ($t in @($p.Threads | Select-Object -First 24)) {
    $reason=if ($t.ThreadState -eq 'Wait') { [string]$t.WaitReason } else { '' }
    $threads+=@{id=$t.Id;state=[string]$t.ThreadState;wait=$reason}
  }
  $modules=@()
  try { $modules=@($p.Modules | Select-Object -First 40 | ForEach-Object { $_.ModuleName }) } catch { }
  return @{pid=$p.Id;name=$p.ProcessName;cpu=$p.CPU;workingSet=$p.WorkingSet64;start=$p.StartTime.ToUniversalTime().ToString('o');threads=$threads;modules=$modules;window=$p.MainWindowTitle}
}

if ($VerifyStackCapture) {
  $owned=Start-Process powershell.exe -ArgumentList '-NoProfile -NonInteractive -Command Start-Sleep 30' -PassThru -NoNewWindow
  $path=Join-Path $env:TEMP ('cbx-stack-canary-'+[guid]::NewGuid().ToString('N')+'.txt')
  try {
    Start-Sleep -Milliseconds 500
    Save-OwnedStack $owned.Id $path
    $frames=@(Get-Content $path | Where-Object { $_ -match '!|\+0x' })
    Write-Host "Stack canary frames=$($frames.Count)"
    if (-not $frames.Count) { throw 'Stack capture retained no native frames' }
  } finally {
    if (-not $owned.HasExited) { $owned.Kill(); [void]$owned.WaitForExit(5000) }
    $owned.Dispose(); Remove-Item -LiteralPath $path -ErrorAction SilentlyContinue
  }
  exit 0
}
$state=Get-Content -Raw $StatePath | ConvertFrom-Json
$seen=@{}; $stackSeen=@{}; $until=[DateTime]::UtcNow.AddSeconds(45)
while (-not (Test-Path "$StatePath.done") -and [DateTime]::UtcNow -lt $until) {
  try {
    Save-NonAdminOutput $state.stage ($StatePath+'.output')
    $trace=Join-Path $state.stage ($state.phase+'.diagnostic.json')
    if (Test-Path $trace) {
      $phase=Get-Content -Raw $trace
      [IO.File]::WriteAllText(($StatePath+'.phase.json'),$phase)
    }
    $owned=@([int]$state.pid)
    $owned+=@(Get-Process -IncludeUserName -ErrorAction SilentlyContinue | Where-Object ProcessName -in @('powershell','node') | Where-Object UserName -eq "$env:COMPUTERNAME\$($state.name)" | ForEach-Object Id)
    $rows=@()
    foreach ($id in @($owned | Sort-Object -Unique)) {
      $rows+=Get-OwnedProcessSnapshot $id
      if (([DateTime]::UtcNow-[DateTime]::Parse($state.utc)).TotalSeconds -ge 2 -and -not $stackSeen.ContainsKey($id) -and $stackSeen.Count -lt 4) {
        $stackSeen[$id]=$true
        Save-OwnedStack $id ($StatePath+'.stack-'+$id+'.txt')
      }
    }
    [Console]::Out.WriteLine((@{utc=[DateTime]::UtcNow.ToString('o');phase=$state.phase;controller=$state.pid;processes=$rows}|ConvertTo-Json -Compress -Depth 8)); [Console]::Out.Flush()
  } catch { [Console]::Out.WriteLine('owned snapshot unavailable: '+$_.Exception.Message) }
  Start-Sleep -Seconds 1
}
