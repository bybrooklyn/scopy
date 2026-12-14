# scopy: share one folder of this computer through a link.
#
# This script downloads scopy.exe, checks it against the release's
# checksums, and runs it. In PowerShell:
#
#   irm https://raw.githubusercontent.com/bybrooklyn/scopy/main/get.ps1 | iex
#
# With a folder and options:
#
#   & ([scriptblock]::Create((irm https://raw.githubusercontent.com/bybrooklyn/scopy/main/get.ps1))) C:\Share --write
#
# It keeps scopy.exe in %LOCALAPPDATA%\scopy and installs nothing else.
# Works in Windows PowerShell 5.1 and PowerShell 7. Errors throw instead
# of calling exit, which would close the window under "irm | iex".

function Invoke-Scopy {
    param([string[]]$ScopyArgs)

    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # the progress bar makes 5.1 downloads crawl
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $repo = 'bybrooklyn/scopy'
    if ($env:SCOPY_REPO) { $repo = $env:SCOPY_REPO }

    # A 32-bit PowerShell on 64-bit Windows reports x86 here; the real
    # machine is in PROCESSOR_ARCHITEW6432.
    $cpu = $env:PROCESSOR_ARCHITECTURE
    if ($env:PROCESSOR_ARCHITEW6432) { $cpu = $env:PROCESSOR_ARCHITEW6432 }
    switch ($cpu) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default { throw "scopy: there's no Windows build for $cpu yet" }
    }

    $asset = "scopy-windows-$arch.exe"
    $base = "https://github.com/$repo/releases/latest/download"
    $dir = Join-Path $env:LOCALAPPDATA 'scopy'
    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    $exe = Join-Path $dir 'scopy.exe'
    $sums = Join-Path $dir 'checksums.txt'

    Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $sums
    $want = $null
    foreach ($line in Get-Content $sums) {
        $parts = $line.Trim() -split '\s+'
        if ($parts.Count -ge 2 -and $parts[1].TrimStart('*') -eq $asset) { $want = $parts[0].ToLower() }
    }
    Remove-Item -Force $sums
    if (-not $want) { throw "scopy: the latest release has no $asset" }

    # Download only when the copy we have isn't the latest.
    $have = ''
    if (Test-Path $exe) { $have = (Get-FileHash -Algorithm SHA256 $exe).Hash.ToLower() }
    if ($have -ne $want) {
        Write-Host "Downloading scopy for windows/$arch..."
        $tmp = "$exe.download"
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile $tmp
        if ((Get-FileHash -Algorithm SHA256 $tmp).Hash.ToLower() -ne $want) {
            Remove-Item -Force $tmp
            throw "scopy: the download doesn't match its checksum; not running it"
        }
        Move-Item -Force $tmp $exe
    }

    # Native stderr must not become a terminating error in 5.1.
    $ErrorActionPreference = 'Continue'
    & $exe @ScopyArgs
}

Invoke-Scopy -ScopyArgs $args
