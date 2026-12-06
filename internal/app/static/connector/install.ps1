# One-line installer for iosbk-connector (Windows PowerShell 5.1+).
# Downloads the matching binary and iosbk-connector-sha256sums.txt from GitHub
# Releases (or -DownloadBase), verifies SHA-256, and starts `connect`.
param(
    [Parameter(Mandatory = $true)][string]$Server,
    [Parameter(Mandatory = $true)][string]$Code,
    [string]$Version = '',
    [string]$DownloadBase = '',
    [switch]$Insecure
)

$ErrorActionPreference = 'Stop'
$Server = $Server.TrimEnd('/')

# PowerShell 5.1 defaults to TLS 1.0 unless TLS 1.2 is explicitly enabled.
try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
} catch {}

$arch = if ([Environment]::Is64BitOperatingSystem) {
    if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64' -or $env:PROCESSOR_ARCHITEW6432 -eq 'ARM64') { 'arm64' } else { 'amd64' }
} else { throw 'unsupported architecture: 32-bit Windows is not supported' }
if ($arch -eq 'arm64') { throw 'Windows ARM64 is not built yet; use an x64 machine' }

$isReleaseVersion = $Version -match '^v[0-9]+\.[0-9]+\.[0-9]+'
if (-not [string]::IsNullOrWhiteSpace($DownloadBase)) {
    $base = $DownloadBase.TrimEnd('/')
} elseif ($isReleaseVersion) {
    $base = "https://github.com/razeencheng/iosbackup/releases/download/$Version"
} else {
    $base = 'https://github.com/razeencheng/iosbackup/releases/latest/download'
}

$installDir = Join-Path $env:LOCALAPPDATA 'Programs\iosbk-connector'
New-Item -ItemType Directory -Force -Path $installDir | Out-Null
$exePath = Join-Path $installDir 'iosbk-connector.exe'
$asset = "iosbk-connector-windows-$arch.exe"

$needDownload = $true
if ((Test-Path $exePath) -and $isReleaseVersion) {
    try {
        $installedVer = (& $exePath version 2>$null | Select-Object -First 1)
        if ($installedVer -and $installedVer.Trim() -eq "iosbk-connector $Version") {
            Write-Host "reusing installed $($installedVer.Trim()) at $exePath"
            $needDownload = $false
        }
    } catch {}
}

function Invoke-ConnectorDownload {
    param([string]$Uri, [string]$OutFile, [bool]$SkipTLS)
    $dl = @{ Uri = $Uri; OutFile = $OutFile; UseBasicParsing = $true }
    if ($SkipTLS -and $Uri -like 'https://*') {
        if ($PSVersionTable.PSVersion.Major -ge 6) {
            $dl.SkipCertificateCheck = $true
            Invoke-WebRequest @dl
            return
        }
        $prevCallback = [System.Net.ServicePointManager]::ServerCertificateValidationCallback
        try {
            [System.Net.ServicePointManager]::ServerCertificateValidationCallback = { $true }
            Invoke-WebRequest @dl
        } finally {
            [System.Net.ServicePointManager]::ServerCertificateValidationCallback = $prevCallback
        }
        return
    }
    Invoke-WebRequest @dl
}

if ($needDownload) {
    $tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("iosbk-connector-" + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Force -Path $tmpDir | Out-Null
    $partPath = Join-Path $tmpDir $asset
    $sumsPath = Join-Path $tmpDir 'iosbk-connector-sha256sums.txt'
    $skipDownloadTLS = [bool]($Insecure -and -not [string]::IsNullOrWhiteSpace($DownloadBase))
    try {
        Write-Host "downloading $asset from $base ..."
        Invoke-ConnectorDownload -Uri "$base/$asset" -OutFile $partPath -SkipTLS $skipDownloadTLS
        Invoke-ConnectorDownload -Uri "$base/iosbk-connector-sha256sums.txt" -OutFile $sumsPath -SkipTLS $skipDownloadTLS

        $expected = $null
        foreach ($line in (Get-Content -Path $sumsPath)) {
            if ($line -match '^\s*([0-9a-fA-F]{64})\s+\*?(.+?)\s*$' -and $Matches[2] -eq $asset) {
                $expected = $Matches[1].ToLowerInvariant()
                break
            }
        }
        if (-not $expected) {
            throw "missing or malformed SHA-256 entry for $asset"
        }
        $actual = (Get-FileHash -Path $partPath -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actual -ne $expected) {
            throw "SHA-256 mismatch for $asset (expected $expected, got $actual)"
        }
        Move-Item -Force -Path $partPath -Destination $exePath
        Write-Host "installed $exePath (SHA-256 verified)"
    } finally {
        Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -Path $tmpDir
    }
}

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$entries = @()
if (-not [string]::IsNullOrWhiteSpace($userPath)) {
    $entries = $userPath -split ';' | Where-Object { $_ -ne '' }
}
if ($entries -notcontains $installDir) {
    $newPath = if ($entries.Count -eq 0) { $installDir } else { ($entries + $installDir) -join ';' }
    [Environment]::SetEnvironmentVariable('Path', $newPath, 'User')
    Write-Host "note: added $installDir to user PATH (new terminals only)"
}

$connectArgs = @('connect', '--server', $Server, '--code', $Code)
if ($Insecure) { $connectArgs += '--insecure' }
& $exePath @connectArgs
if ($LASTEXITCODE -ne 0) { throw "iosbk-connector exited with $LASTEXITCODE" }
