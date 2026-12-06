#!/bin/sh
# iosbk-assistant 一键安装脚本（macOS / Linux，POSIX sh）。
# 由 NAS 自身托管：二进制从 <server>/assistant/download 按本机平台拉取，不依赖 GitHub。
#
# 用法（NAS「添加设备」页面给出的命令）：
#   curl -fsSL http://<nas>:9000/static/assistant/install.sh | sh -s -- --server http://<nas>:9000 --code <CODE>
# 可选：--insecure（自签名 HTTPS）。
set -eu

SERVER=""
CODE=""
INSECURE=""
CURL_INSECURE=""

while [ $# -gt 0 ]; do
    case "$1" in
        --server) SERVER="$2"; shift 2 ;;
        --code) CODE="$2"; shift 2 ;;
        --insecure) INSECURE="--insecure"; CURL_INSECURE="--insecure"; shift ;;
        *) echo "unknown argument: $1" >&2; exit 2 ;;
    esac
done
[ -n "$SERVER" ] || { echo "--server is required" >&2; exit 2; }
[ -n "$CODE" ] || { echo "--code is required" >&2; exit 2; }
SERVER="${SERVER%/}"

os=$(uname -s)
arch=$(uname -m)
case "$os" in
    Darwin) goos="darwin" ;;
    Linux) goos="linux" ;;
    *) echo "unsupported OS: $os (on Windows use the PowerShell command)" >&2; exit 1 ;;
esac
case "$arch" in
    x86_64|amd64) goarch="amd64" ;;
    arm64|aarch64) goarch="arm64" ;;
    *) echo "unsupported architecture: $arch" >&2; exit 1 ;;
esac

install_dir="${HOME}/.local/bin"
if ! { mkdir -p "${install_dir}" 2>/dev/null && [ -w "${install_dir}" ]; }; then
    install_dir="/usr/local/bin"
fi
target="${install_dir}/iosbk-assistant"

echo "downloading iosbk-assistant-${goos}-${goarch} from ${SERVER} ..."
# shellcheck disable=SC2086
curl -fsSL $CURL_INSECURE "${SERVER}/assistant/download?os=${goos}&arch=${goarch}" -o "${target}.part"
chmod 0755 "${target}.part"
mv "${target}.part" "${target}"
echo "installed ${target}"

case ":${PATH}:" in
    *":${install_dir}:"*) ;;
    *) echo "note: add ${install_dir} to PATH to reuse the assistant later" >&2 ;;
esac

# shellcheck disable=SC2086
exec "${target}" install --server "${SERVER}" --code "${CODE}" $INSECURE
