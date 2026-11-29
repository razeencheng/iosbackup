# iosbk-assistant 一键安装脚本（Windows PowerShell）。由 NAS 自身托管：
# 二进制从 <server>/assistant/download 拉取，不依赖 GitHub。
#
# 用法（NAS「添加设备」页面给出的命令）：
#   & ([scriptblock]::Create((iwr 'http://<nas>:9000/static/assistant/install.ps1' -UseBasicParsing))) -Server 'http://<nas>:9000' -Code '<CODE>'
# 可选：-Insecure（自签名 HTTPS）。
param(
    [Parameter(Mandatory = $true)][string]$Server,
    [Parameter(Mandatory = $true)][string]$Code,
    [switch]$Insecure
)

$ErrorActionPreference = 'Stop'
$Server = $Server.TrimEnd('/')

$arch = if ([Environment]::Is64BitOperatingSystem) {
    if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64' -or $env:PROCESSOR_ARCHITEW6432 -eq 'ARM64') { 'arm64' } else { 'amd64' }
} else { throw 'unsupported architecture: 32-bit Windows is not supported' }
if ($arch -eq 'arm64') { throw 'Windows ARM64 is not built yet; use an x64 machine' }

$installDir = Join-Path $env:LOCALAPPDATA 'Programs\iosbk-assistant'
New-Item -ItemType Directory -Force -Path $installDir | Out-Null
$exePath = Join-Path $installDir 'iosbk-assistant.exe'
$partPath = "$exePath.part"

Write-Host "downloading iosbk-assistant-windows-$arch from $Server ..."
$dl = @{ Uri = "$Server/assistant/download?os=windows&arch=$arch"; OutFile = $partPath; UseBasicParsing = $true }
if ($Insecure -and $Server -like 'https://*') { $dl.SkipCertificateCheck = $true }
Invoke-WebRequest @dl
Move-Item -Force -Path $partPath -Destination $exePath
Write-Host "installed $exePath"

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if ($userPath -notlike "*$installDir*") {
    [Environment]::SetEnvironmentVariable('Path', "$userPath;$installDir", 'User')
    Write-Host "note: added $installDir to user PATH (new terminals only)"
}

$args = @('install', '--server', $Server, '--code', $Code)
if ($Insecure) { $args += '--insecure' }
& $exePath @args
if ($LASTEXITCODE -ne 0) { throw "iosbk-assistant exited with $LASTEXITCODE" }
