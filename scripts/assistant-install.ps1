# PowerShell 一键安装脚本（Windows）。NAS 页面给出的 Windows 命令即：
#   powershell -ExecutionPolicy Bypass -Command "iwr https://<nas>/static/assistant-install.ps1 -UseBasicParsing | iex"
# 或带参数：
#   & ([scriptblock]::Create((iwr 'https://<nas>/static/assistant-install.ps1' -UseBasicParsing))) -Server 'https://nas:9000' -Code '123456'
param(
    [Parameter(Mandatory = $true)][string]$Server,
    [Parameter(Mandatory = $true)][string]$Code,
    [string]$Version = $env:IOSBK_ASSISTANT_VERSION,
    [string]$Repo = 'razeencheng/iosbackup'
)

$ErrorActionPreference = 'Stop'
if (-not $Version) { $Version = 'latest' }

$arch = if ([Environment]::Is64BitOperatingSystem) { 'amd64' } else { throw 'unsupported architecture: 32-bit Windows is not supported' }
$name = "iosbk-assistant-windows-$arch"

if ($Version -eq 'latest') {
    $url = "https://github.com/$Repo/releases/latest/download/$name.zip"
} else {
    $url = "https://github.com/$Repo/releases/download/$Version/$name.zip"
}

$tmp = New-Item -ItemType Directory -Path (Join-Path ([System.IO.Path]::GetTempPath()) ([System.Guid]::NewGuid().ToString()))
try {
    Write-Host "downloading $name ..."
    $zipPath = Join-Path $tmp 'assistant.zip'
    Invoke-WebRequest -Uri $url -OutFile $zipPath -UseBasicParsing
    Expand-Archive -Path $zipPath -DestinationPath $tmp -Force

    $installDir = Join-Path $env:LOCALAPPDATA 'Programs\iosbk-assistant'
    New-Item -ItemType Directory -Force -Path $installDir | Out-Null
    $exePath = Join-Path $installDir 'iosbk-assistant.exe'
    Copy-Item (Join-Path $tmp 'iosbk-assistant.exe') $exePath -Force
    Write-Host "installed $exePath"

    & $exePath install --server $Server --code $Code
    if ($LASTEXITCODE -ne 0) { throw "iosbk-assistant exited with $LASTEXITCODE" }
} finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}
