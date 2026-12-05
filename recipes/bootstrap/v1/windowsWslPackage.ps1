if (-not (Test-Path -LiteralPath $wslKernelMarker)) {
  if (Get-Service -Name WSLService -ErrorAction SilentlyContinue) {
    wsl.exe --update --web-download | Out-Host
    if ($LASTEXITCODE -ne 0) { throw "wsl --update --web-download failed with exit $LASTEXITCODE" }
  } else {
    $msi = Join-Path $env:TEMP ("crabbox-wsl-" + [Guid]::NewGuid().ToString("N") + ".msi")
    try {
      Retry { Invoke-WebRequest -Uri {{ps:wslX64MSIURL}} -OutFile $msi -UseBasicParsing }
      Assert-CrabboxFileSHA256 $msi {{ps:wslX64MSISHA256}}
      $install = Start-Process -FilePath msiexec.exe -ArgumentList "/i `"$msi`" /qn /norestart" -Wait -PassThru
      if ($install.ExitCode -notin 0, 3010) { throw "WSL package installation failed with exit $($install.ExitCode)" }
    } finally {
      Remove-Item -Force -LiteralPath $msi -ErrorAction SilentlyContinue
    }
  }
  Restart-CrabboxBootstrap $wslKernelMarker
}
