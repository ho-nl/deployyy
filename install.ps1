# Installs the newest release of the deployyy CLI in %USERPROFILE%\.local\bin.
& {
  $ErrorActionPreference = "Stop"
  $ProgressPreference = "SilentlyContinue"

  $archRaw = if ([Environment]::Is64BitOperatingSystem) {
    try {
      [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
    } catch {
      if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    }
  } else {
    $env:PROCESSOR_ARCHITECTURE
  }

  switch -Regex ($archRaw) {
    '^(X64|AMD64)$' { $arch = 'amd64' }
    '^ARM64$'       { $arch = 'arm64' }
    default         { throw "No deployyy release for $archRaw" }
  }

  $name = "deployyy-windows-$arch.exe"
  $release = "https://github.com/ho-nl/deployyy/releases/latest/download"
  $bin = Join-Path $HOME ".local\bin"
  $download = Join-Path ([System.IO.Path]::GetTempPath()) ("deployyy-" + [System.Guid]::NewGuid().ToString("N"))
  New-Item -ItemType Directory -Path $download -Force | Out-Null

  try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    $binaryPath = Join-Path $download $name
    $sumsPath = Join-Path $download "SHA256SUMS"
    Invoke-WebRequest -UseBasicParsing -Uri "$release/$name" -OutFile $binaryPath
    Invoke-WebRequest -UseBasicParsing -Uri "$release/SHA256SUMS" -OutFile $sumsPath

    $sum = (Get-FileHash -Path $binaryPath -Algorithm SHA256).Hash.ToLowerInvariant()
    $expected = "$sum  $name"
    $matched = Get-Content -Path $sumsPath | Where-Object { $_ -eq $expected }
    if (-not $matched) {
      throw "The checksum of $name is wrong"
    }

    New-Item -ItemType Directory -Path $bin -Force | Out-Null
    $target = Join-Path $bin "deployyy.exe"
    $old = "$target.old"
    if (Test-Path $old) {
      Remove-Item -Path $old -Force -ErrorAction SilentlyContinue
    }
    if (Test-Path $target) {
      Move-Item -Path $target -Destination $old -Force
    }
    try {
      Move-Item -Path $binaryPath -Destination $target -Force
    } catch {
      if (Test-Path $old) {
        Move-Item -Path $old -Destination $target -Force -ErrorAction SilentlyContinue
      }
      throw
    }
    if (Test-Path $old) {
      Remove-Item -Path $old -Force -ErrorAction SilentlyContinue
    }

    $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
    $entries = @()
    if ($userPath) {
      $entries = @($userPath -split ';' | Where-Object { $_ -ne '' })
    }
    $normalizedBin = $bin.TrimEnd('\')
    $hasBin = @($entries | Where-Object { $_.TrimEnd('\') -ieq $normalizedBin }).Count -gt 0
    if (-not $hasBin) {
      $newUserPath = if ($entries.Count -gt 0) { ($entries + $bin) -join ';' } else { $bin }
      [Environment]::SetEnvironmentVariable("Path", $newUserPath, "User")
    }
    $sessionEntries = @($env:Path -split ';' | Where-Object { $_ -ne '' })
    if (@($sessionEntries | Where-Object { $_.TrimEnd('\') -ieq $normalizedBin }).Count -eq 0) {
      $env:Path = "$bin;$env:Path"
    }

    $installedVersion = & $target --version
    Write-Output "Installed $installedVersion in $bin"
    if (-not $hasBin) {
      Write-Output "Added $bin to your user PATH. Open a new terminal if deployyy is not found."
    }
  } finally {
    Remove-Item -Path $download -Recurse -Force -ErrorAction SilentlyContinue
  }
}
