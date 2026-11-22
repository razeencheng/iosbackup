#!/bin/sh
# iosbk-assistant 一键安装脚本（POSIX sh，兼容 PowerShell 下载执行与 sh <(curl) 两种用法）。
#
# 用法（NAS 页面会给出完整命令）：
#   curl -fsSL https://<nas>/static/assistant-install.sh | sh -s -- --server https://nas:9000 --code 123456
#
# 行为：
#   1. 检测平台（windows 由 PowerShell 包装脚本另行处理；此脚本服务 macOS/Linux）
#   2. 从 GitHub Releases 下载对应架构的 iosbk-assistant 预编译产物
#   3. 安装到 ~/.local/bin（或 /usr/local/bin，取可写者）
#   4. 以给定 --server/--code 执行 install
set -eu

SERVER=""
CODE=""
ASSISTANT_VERSION="${IOSBK_ASSISTANT_VERSION:-latest}"
REPO="${IOSBK_ASSISTANT_REPO:-razeencheng/iosbackup}"

while [ $# -gt 0 ]; do
    case "$1" in
        --server) SERVER="$2"; shift 2 ;;
        --code) CODE="$2"; shift 2 ;;
        *) echo "unknown argument: $1" >&2; exit 2 ;;
    esac
done

[ -n "$SERVER" ] || { echo "--server is required" >&2; exit 2; }
[ -n "$CODE" ] || { echo "--code is required" >&2; exit 2; }

os=$(uname -s)
arch=$(uname -m)
case "$os" in
    Darwin) platform="darwin" ;;
    Linux) platform="linux" ;;
    *) echo "unsupported OS: $os (use the PowerShell one-liner on Windows)" >&2; exit 1 ;;
esac
case "$arch" in
    x86_64|amd64) goarch="amd64" ;;
    arm64|aarch64) goarch="arm64" ;;
    *) echo "unsupported architecture: $arch" >&2; exit 1 ;;
esac

name="iosbk-assistant-${platform}-${goarch}"
if [ "$ASSISTANT_VERSION" = "latest" ]; then
    download_url="https://github.com/${REPO}/releases/latest/download/${name}.tar.gz"
else
    download_url="https://github.com/${REPO}/releases/download/${ASSISTANT_VERSION}/${name}.tar.gz"
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
echo "downloading ${name} ..."
curl -fsSL "$download_url" -o "$tmp/assistant.tar.gz"
tar -xzf "$tmp/assistant.tar.gz" -C "$tmp"

install_dir="${HOME}/.local/bin"
if [ ! -w "${install_dir}" ] && [ ! -d "${install_dir}" ] && mkdir -p "${install_dir}" 2>/dev/null; then
    :
fi
if ! { mkdir -p "${install_dir}" && [ -w "${install_dir}" ]; }; then
    install_dir="/usr/local/bin"
fi
install -m 0755 "$tmp/iosbk-assistant" "${install_dir}/iosbk-assistant"
echo "installed ${install_dir}/iosbk-assistant"

exec "${install_dir}/iosbk-assistant" install --server "$SERVER" --code "$CODE"
