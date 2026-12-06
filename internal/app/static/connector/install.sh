#!/bin/sh
# One-line installer for iosbk-connector (macOS / Linux, POSIX sh).
# Downloads the matching binary and iosbk-connector-sha256sums.txt from GitHub
# Releases (or --download-base), verifies SHA-256, and starts `connect`.
set -eu

SERVER=""
CODE=""
VERSION=""
DOWNLOAD_BASE=""
INSECURE=""

while [ $# -gt 0 ]; do
    case "$1" in
        --server) SERVER="$2"; shift 2 ;;
        --code) CODE="$2"; shift 2 ;;
        --version) VERSION="$2"; shift 2 ;;
        --download-base) DOWNLOAD_BASE="$2"; shift 2 ;;
        --insecure) INSECURE="--insecure"; shift ;;
        *) echo "unknown argument: $1" >&2; exit 2 ;;
    esac
done
[ -n "$SERVER" ] || { echo "--server is required" >&2; exit 2; }
[ -n "$CODE" ] || { echo "--code is required" >&2; exit 2; }
SERVER="${SERVER%/}"

is_release_version() {
    printf '%s' "$1" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+'
}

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

install_dir="${IOSBK_CONNECTOR_INSTALL_DIR:-${HOME}/.local/bin}"
if ! { mkdir -p "${install_dir}" 2>/dev/null && [ -w "${install_dir}" ]; }; then
    install_dir="/usr/local/bin"
fi
target="${install_dir}/iosbk-connector"
asset="iosbk-connector-${goos}-${goarch}"

if [ -n "$DOWNLOAD_BASE" ]; then
    base="${DOWNLOAD_BASE%/}"
elif is_release_version "$VERSION"; then
    base="https://github.com/razeencheng/iosbackup/releases/download/${VERSION}"
else
    base="https://github.com/razeencheng/iosbackup/releases/latest/download"
fi

need_download=1
if [ -x "${target}" ] && is_release_version "$VERSION"; then
    installed_ver=$("${target}" version 2>/dev/null || true)
    if [ "${installed_ver}" = "iosbk-connector ${VERSION}" ]; then
        echo "reusing installed ${installed_ver} at ${target}"
        need_download=0
    fi
fi

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print tolower($1)}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print tolower($1)}'
    else
        echo "error: neither sha256sum nor shasum is installed; cannot verify download" >&2
        return 1
    fi
}

if [ "${need_download}" -eq 1 ]; then
    tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/iosbk-connector.XXXXXX")
    cleanup() { rm -rf "${tmp_dir}"; }
    trap cleanup EXIT

    curl_tls=""
    if [ -n "$INSECURE" ] && [ -n "$DOWNLOAD_BASE" ]; then
        curl_tls="--insecure"
    fi

    echo "downloading ${asset} from ${base} ..."
    # shellcheck disable=SC2086
    curl -fsSL $curl_tls "${base}/${asset}" -o "${tmp_dir}/${asset}"
    # shellcheck disable=SC2086
    curl -fsSL $curl_tls "${base}/iosbk-connector-sha256sums.txt" -o "${tmp_dir}/sha256sums.txt"

    expected=$(awk -v f="${asset}" '$2 == f || $2 == ("*" f) { print tolower($1); exit }' "${tmp_dir}/sha256sums.txt")
    if ! printf '%s' "${expected}" | grep -Eq '^[0-9a-f]{64}$'; then
        echo "error: missing or malformed SHA-256 entry for ${asset}" >&2
        exit 1
    fi
    actual=$(sha256_file "${tmp_dir}/${asset}")
    if [ "${actual}" != "${expected}" ]; then
        echo "error: SHA-256 mismatch for ${asset} (expected ${expected}, got ${actual})" >&2
        exit 1
    fi

    chmod 0755 "${tmp_dir}/${asset}"
    mv "${tmp_dir}/${asset}" "${target}"
    rm -rf "${tmp_dir}"
    trap - EXIT
    echo "installed ${target} (SHA-256 verified)"
fi

case ":${PATH}:" in
    *":${install_dir}:"*) ;;
    *) echo "note: add ${install_dir} to PATH to reuse iosbk-connector later" >&2 ;;
esac

# shellcheck disable=SC2086
exec "${target}" connect --server "${SERVER}" --code "${CODE}" $INSECURE
