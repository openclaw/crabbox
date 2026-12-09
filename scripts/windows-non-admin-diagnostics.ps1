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
if ($WatchStatePath) {
  $seen = @{}; $ticks = 0
  while (-not (Test-Path "$WatchStatePath.done") -and $ticks -lt 1200) {
    $ticks++
    try {
      $state = Get-Content -Raw -LiteralPath $WatchStatePath | ConvertFrom-Json
      Save-NonAdminOutput $state.stage ($WatchStatePath + '.output')
      $owned = @()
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
          if ($p) { $snapshot += @{pid=$p.Id;name=$p.ProcessName;cpu=$p.CPU;workingSet=$p.WorkingSet64} }
          [Console]::Out.WriteLine((@{utc=[DateTime]::UtcNow.ToString('o');operation='diagnostic.children.begin';parent=$id}|ConvertTo-Json -Compress))
          foreach ($child in Get-CimInstance Win32_Process -Filter "ParentProcessId=$id" -OperationTimeoutSec 2) {
            $snapshot += @{pid=$child.ProcessId;parent=$id;name=$child.Name}
          }
        }
        $json = @{utc=[DateTime]::UtcNow.ToString('o');operation='owned-processes';task=$state.name;instance=$state.instance;phase=$state.phase;processes=$snapshot}|ConvertTo-Json -Compress -Depth 5
        [IO.File]::AppendAllText(($WatchStatePath+'.processes.jsonl'),$json+[Environment]::NewLine)
        [Console]::Out.WriteLine($json)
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
