param([string]$ScriptPath = (Join-Path $PSScriptRoot 'test-windows-non-admin.ps1'), [switch]$VerifyExitPropagation)
$ErrorActionPreference = 'Stop'
$shell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
if ($VerifyExitPropagation) {
  foreach ($path in @($PSCommandPath, (Join-Path $PSScriptRoot 'windows-non-admin.ps1'), (Join-Path $PSScriptRoot 'test-windows-non-admin.ps1'), (Join-Path $PSScriptRoot 'windows-non-admin-diagnostics.ps1'))) {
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
