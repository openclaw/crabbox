param([string]$ScriptPath = (Join-Path $PSScriptRoot 'test-windows-non-admin.ps1'), [switch]$VerifyExitPropagation)
$ErrorActionPreference = 'Stop'
$shell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
if ($VerifyExitPropagation) {
  foreach ($path in @($PSCommandPath, (Join-Path $PSScriptRoot 'windows-non-admin.ps1'), (Join-Path $PSScriptRoot 'test-windows-non-admin.ps1'), (Join-Path $PSScriptRoot 'windows-non-admin-diagnostics.ps1'), (Join-Path $PSScriptRoot 'observe-nonadmin-startup.ps1'))) {
    $tokens=$null; $parseErrors=$null
    [void][Management.Automation.Language.Parser]::ParseFile($path, [ref]$tokens, [ref]$parseErrors)
    if ($parseErrors.Count) { throw ($parseErrors.Message -join '; ') }
  }
  $helper = Get-Content -Raw (Join-Path $PSScriptRoot 'windows-non-admin.ps1')
  foreach ($name in @('probe', 'runner', 'controllerSource')) {
    $pattern = '(?ms)^\s*\$' + $name + ' = @''\r?\n(.*?)^''@'
    $match = [regex]::Match($helper, $pattern)
    if (-not $match.Success) { throw "Missing embedded script: $name" }
    $tokens=$null; $parseErrors=$null
    [void][Management.Automation.Language.Parser]::ParseInput($match.Groups[1].Value, [ref]$tokens, [ref]$parseErrors)
    if ($parseErrors.Count) { throw ($name + ': ' + ($parseErrors.Message -join '; ')) }
  }
  $scratch = Join-Path $env:TEMP ('cbx-exit-canary-' + [guid]::NewGuid().ToString('N'))
  New-Item -ItemType Directory -Path $scratch | Out-Null
  try {
    foreach ($mode in @('console', 'stream')) {
      $readerPath=Join-Path $scratch ("input-$mode.ps1")
      $read=if ($mode -eq 'console') { '$value=[Console]::In.ReadLine()' } else { '$reader=[IO.StreamReader]::new([Console]::OpenStandardInput(),[Text.Encoding]::UTF8,$true);$value=$reader.ReadLine();$reader.Dispose()' }
      [IO.File]::WriteAllText($readerPath, ($read + '; if ($value -ceq "input-canary") { exit 0 }; if ($value -ceq ([char]0xfeff + "input-canary")) { exit 12 }; exit 13'))
      $p=[Diagnostics.Process]::new()
      $p.StartInfo.FileName=$shell
      $p.StartInfo.Arguments='-NoProfile -NonInteractive -File "'+$readerPath+'"'
      $p.StartInfo.UseShellExecute=$false
      $p.StartInfo.CreateNoWindow=$true
      $p.StartInfo.RedirectStandardInput=$true
      try {
        [void]$p.Start(); $p.StandardInput.WriteLine('input-canary'); $p.StandardInput.Close()
        if (-not $p.WaitForExit(10000)) { $p.Kill(); [void]$p.WaitForExit(5000); throw 'Input canary timed out' }
        Write-Host "Non-secret input canary reader=$mode exit=$($p.ExitCode)"
        if ($mode -eq 'stream' -and $p.ExitCode -ne 0) { throw 'BOM-aware input did not round-trip' }
      } finally { $p.Dispose() }
    }
    foreach ($expected in @(0, 37)) {
      $sentinel = Join-Path $scratch ('exit-' + $expected + '.ps1')
      [IO.File]::WriteAllText($sentinel, "exit $expected")
      & $shell -NoLogo -NoProfile -NonInteractive -File $PSCommandPath -ScriptPath $sentinel
      $actual = $LASTEXITCODE
      [Console]::Out.WriteLine((@{utc=[DateTime]::UtcNow.ToString('o');operation='exit-canary';expected=$expected;actual=$actual}|ConvertTo-Json -Compress))
      if ($null -eq $actual -or $actual -ne $expected) { throw "Child exit propagation failed: expected=$expected actual=$actual" }
    }
  } finally { Remove-Item -LiteralPath $scratch -Recurse -Force }
  exit 0
}
& $shell -NoLogo -NoProfile -NonInteractive -File $ScriptPath
$code = $LASTEXITCODE
if ($null -eq $code) { throw 'Native child exit status was not captured' }
[Console]::Out.WriteLine((@{utc=[DateTime]::UtcNow.ToString('o');operation='child-completed';exitCode=$code}|ConvertTo-Json -Compress))
exit $code
