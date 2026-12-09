param([string]$WatchStatePath)
$ErrorActionPreference = 'Stop'
function Save-NonAdminOutput([string]$Stage, [string]$Destination) {
  if (-not (Test-Path "$Stage\output")) { return }
  New-Item -ItemType Directory -Path $Destination -Force | Out-Null
  foreach ($file in Get-ChildItem "$Stage\output" -File) {
    if ($file.Name -notmatch '^(preflight|test|node)\.(started|stdout|stderr|start-error|trace\.jsonl)$') { continue }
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
if ($WatchStatePath) {
  $seen = @{}; $ticks = 0; $ownershipErrors = 0; $eventSeen = @{}
  while (-not (Test-Path "$WatchStatePath.done") -and $ticks -lt 1200) {
    $ticks++
    try {
      $state = Get-Content -Raw -LiteralPath $WatchStatePath | ConvertFrom-Json
      Save-NonAdminOutput $state.stage ($WatchStatePath + '.output')
      $owned = @([int]$state.pid)
      foreach ($candidate in Get-CimInstance Win32_Process -OperationTimeoutSec 2) {
        try {
          if ((Invoke-CimMethod -InputObject $candidate -MethodName GetOwnerSid -ErrorAction Stop -OperationTimeoutSec 2).Sid -eq $state.sid) { $owned += [int]$candidate.ProcessId }
        } catch { $ownershipErrors++ }
      }
      foreach ($file in Get-ChildItem "$($state.stage)\output\*.trace.jsonl" -ErrorAction SilentlyContinue) {
        $lines = @(Get-Content -LiteralPath $file.FullName)
        $n = if ($seen.ContainsKey($file.Name)) { $seen[$file.Name] } else { 0 }
        for ($i=$n; $i -lt $lines.Count; $i++) { [Console]::Out.WriteLine($lines[$i]) }
        $seen[$file.Name] = $lines.Count
        foreach ($line in $lines) {
          try { $event = $line | ConvertFrom-Json; if ($event.sid -eq $state.sid) { $owned += [int]$event.pid } } catch { }
        }
      }
      if ($ticks % 3 -eq 0) {
        $ids = @($owned | Sort-Object -Unique)
        $snapshot = @()
        foreach ($id in $ids) {
          $p = Get-Process -Id $id -ErrorAction SilentlyContinue
          if ($p) { $snapshot += Get-OwnedProcessSnapshot $id }
          [Console]::Out.WriteLine((@{utc=[DateTime]::UtcNow.ToString('o');operation='diagnostic.children.begin';parent=$id}|ConvertTo-Json -Compress))
          foreach ($child in Get-CimInstance Win32_Process -Filter "ParentProcessId=$id" -OperationTimeoutSec 2) {
            $entry=Get-OwnedProcessSnapshot $child.ProcessId; $entry.parent=$id; $snapshot += $entry
          }
        }
        $json = @{ownershipErrors=$ownershipErrors;utc=[DateTime]::UtcNow.ToString('o');operation='owned-processes';task=$state.name;instance=$state.instance;phase=$state.phase;processes=$snapshot}|ConvertTo-Json -Compress -Depth 8
        [IO.File]::AppendAllText(($WatchStatePath+'.processes.jsonl'),$json+[Environment]::NewLine)
        $files=@()
        foreach ($f in Get-ChildItem ($WatchStatePath+'.output') -File -ErrorAction SilentlyContinue) {
          if ($f.Name -notmatch '\.trace\.jsonl$') { $files+=@{name=$f.Name;length=$f.Length;content=([IO.File]::ReadAllText($f.FullName))} }
        }
        [Console]::Out.WriteLine((@{utc=[DateTime]::UtcNow.ToString('o');operation='owned-output';files=$files}|ConvertTo-Json -Compress -Depth 5))
        [Console]::Out.WriteLine($json)
        [Console]::Out.Flush()
        if ($ticks % 6 -eq 0) {
          try {
            $events = @(Get-WinEvent -FilterHashtable @{LogName='Microsoft-Windows-TaskScheduler/Operational'; StartTime=(Get-Date).AddMinutes(-2); Id=@(100,101,102,104,106,110,129,200,201,203)} -MaxEvents 100 -ErrorAction Stop | Where-Object { $_.Message -like "*$($state.name)*" })
            foreach ($event in $events) {
              if (-not $eventSeen.ContainsKey($event.RecordId)) {
                $eventSeen[$event.RecordId] = $true
                $entry=@{utc=$event.TimeCreated.ToUniversalTime().ToString('o');id=$event.Id;message=$event.Message}|ConvertTo-Json -Compress
                [IO.File]::AppendAllText(($WatchStatePath+'.events.jsonl'), $entry+[Environment]::NewLine)
              }
            }
          } catch { [Console]::Out.WriteLine('{"operation":"owned-event-query.unavailable"}') }
        }
      }
    } catch { [Console]::Out.WriteLine('{"operation":"diagnostic.snapshot.unavailable"}') }
    Start-Sleep -Seconds 1
  }
  exit 0
}
function Trace-NonAdmin([string]$Operation) {
  try {
    $root=$env:CRABBOX_NON_ADMIN_DIAGNOSTICS
    if (-not $root) { return }
    New-Item -ItemType Directory -Path $root -Force | Out-Null
    $state=@{utc=[DateTime]::UtcNow.ToString('o');operation=$Operation;pid=$PID;name=$name;sid=$sid;stage=$stage;phase=$phase;instance=$instanceID}
    $json=$state|ConvertTo-Json -Compress
    [IO.File]::AppendAllText((Join-Path $root 'parent.jsonl'),$json+[Environment]::NewLine)
    [IO.File]::WriteAllText((Join-Path $root ($name+'.state.json')),$json)
    [Console]::Out.WriteLine($json)
  } catch { [Console]::Out.WriteLine('{"operation":"diagnostic.trace.unavailable"}') }
}
