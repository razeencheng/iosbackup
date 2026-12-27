# =============================================================================
# 生产镜像: usbmuxd (USB) + netmuxd (Wi-Fi/跨子网) + libimobiledevice + Go app
#
# 多阶段:
#   builder         Debian C 栈 + 官方 usbmuxd (--without-systemd --without-udev --without-preflight)
#   netmuxd-builder rust:bookworm 源码编译 netmuxd (需 cmake)
#   go-builder      Go 静态二进制 (CGO_ENABLED=0)
#   deps-analyzer   ldd 收集所有二进制(含 netmuxd)的运行时 .so
#   final-prep      组装最小文件系统 + OpenSSL 兼容 cnf
#   runtime-verify  chroot 动态加载器 --list 闭包/禁用库/usbmuxd -V/许可证强制校验
#   scratch         最终运行时
#
# 版本固定: 各组件用 ARG *_REF 引用(默认主分支)。**首次在 NAS 构建成功后, 用构建日志里
#   的 commit SHA 回填下方 *_REF, 锁定可复现构建**(design §1.6)。libimobiledevice 系列需
#   够新以支持 iPadOS 26, 故默认 master, 锁 SHA 时取构建当时的 master HEAD。
# 构建网络: 默认直连(已实测 github/crates/debian 直连可达且快); 网络受限环境的可选镜像见
#   design §B, 不写入默认构建。
# 架构: 通过 buildx TARGETARCH 支持 linux/amd64 与 linux/arm64/v8。
# =============================================================================

# 组件引用: 已锁定为 2026-06-19 NAS 真机构建通过的各仓库 commit SHA(可复现构建, design §1.6)。
# 各 clone 后 `git checkout <SHA>`(为空则跳过, 用默认分支)。升级组件时改这里并重新真机验证。
ARG LIBPLIST_REF=32428abacb909988e8e960a8845a6430b17b6a60
ARG LIBGLUE_REF=da770a7687f35fbb981db4d7b47b1b032cd5c2c7
ARG LIBUSBMUXD_REF=93eb168bf6b07472d17781328c21df0c60300524
ARG LIBTATSU_REF=60a39f36d719344360ec2e87563ed43f61f0530f
ARG LIBIMD_REF=9d5151f2200f7cc52a2c243df30106b71dfca429
ARG LIBIMD_ENABLE_DEBUG=0
ARG USBMUXD_REF=78a75a31a6c016782a7aeb82cc14b331a7adbc83
ARG NETMUXD_REF=ac8da97420c2ab1f05efcf62b3c7aa0f9c596336

# -----------------------------------------------------------------------------
# Stage 1: C 栈 + 官方 usbmuxd（只管 USB，不跑 mDNS，无 avahi 依赖）
# -----------------------------------------------------------------------------
# 钉到 bookworm（不用 debian:stable）：① 必须与 netmuxd-builder 的 rust:bookworm 同代，
# 否则 netmuxd 的 glibc 与 scratch 运行时库不匹配；② 避免 stable 滚动到新版（trixie）破坏构建。
FROM debian:bookworm@sha256:813017f3d62be4b5891a7acca6a01bdcd4b8513daa81b1ab99d3a50385b26931 AS builder

# Install basic build tools first（software-properties-common 未使用，已移除）
RUN apt-get update && apt-get install -y \
    build-essential \
    pkg-config \
    git \
    autoconf \
    automake \
    libtool-bin \
    cmake \
    patch \
    && rm -rf /var/lib/apt/lists/*

# Install required libraries
# 注意: 不安装 libavahi-client-dev —— 官方 usbmuxd 仅管 USB，不链接 avahi；
#       netmuxd 用纯 Rust mdns-sd。全系统无 avahi。
RUN apt-get update && apt-get install -y \
    libssl-dev \
    libcurl4-openssl-dev \
    libusb-1.0-0-dev \
    doxygen \
    && rm -rf /var/lib/apt/lists/*

# Build libplist first
WORKDIR /build
ARG LIBPLIST_REF
RUN git clone https://github.com/libimobiledevice/libplist.git && \
    cd libplist && { [ -z "$LIBPLIST_REF" ] || git checkout "$LIBPLIST_REF"; } && \
    ./autogen.sh --without-cython && \
    make && \
    make install

# Clone and build libimobiledevice-glue
COPY third_party/patches/libimobiledevice-glue/linux-tcp-autotuning.patch /build/patches/libimobiledevice-glue-linux-tcp-autotuning.patch
ARG LIBGLUE_REF
RUN git clone https://github.com/libimobiledevice/libimobiledevice-glue.git && \
    cd libimobiledevice-glue && { [ -z "$LIBGLUE_REF" ] || git checkout "$LIBGLUE_REF"; } && \
    patch -p1 < /build/patches/libimobiledevice-glue-linux-tcp-autotuning.patch && \
    ./autogen.sh && \
    make && \
    make install

# Clone and build libusbmuxd
ARG LIBUSBMUXD_REF
RUN git clone https://github.com/libimobiledevice/libusbmuxd.git && \
    cd libusbmuxd && { [ -z "$LIBUSBMUXD_REF" ] || git checkout "$LIBUSBMUXD_REF"; } && \
    ./autogen.sh && \
    make && \
    make install

# Clone and build libtatsu
ARG LIBTATSU_REF
RUN git clone https://github.com/libimobiledevice/libtatsu.git && \
    cd libtatsu && { [ -z "$LIBTATSU_REF" ] || git checkout "$LIBTATSU_REF"; } && \
    ./autogen.sh && \
    make && \
    make install

# Clone and build libimobiledevice (master 以支持 iPadOS 26；9d5151f 已包含上游 AFC 接收错误修复)
COPY third_party/patches/libimobiledevice/backup-activity-records.patch /build/patches/libimobiledevice-backup-activity-records.patch
COPY third_party/patches/libimobiledevice/mobilebackup2-hello-cleanup.patch /build/patches/libimobiledevice-mobilebackup2-hello-cleanup.patch
COPY third_party/patches/libimobiledevice/backup-client-initialization.patch /build/patches/libimobiledevice-backup-client-initialization.patch
COPY third_party/patches/libimobiledevice/backup-handshake-diagnostics.patch /build/patches/libimobiledevice-backup-handshake-diagnostics.patch
# 可选诊断开关（默认 0，发布镜像不编译 debug 输出）；
# 上游 configure.ac 只要传入 --enable-debug 或 --disable-debug 都会启用 debug，
# 因此必须通过显式 case 分支在 0 时完全不传该参数。
# 开启（LIBIMD_ENABLE_DEBUG=1）仅将调试代码编入二进制，需手动 `docker exec ... idevicebackup2 -d`
# 才会输出；debug 日志会包含 EscrowBag 与配对相关 plist 载荷，严禁接入自动化备份流程。
ARG LIBIMD_REF
ARG LIBIMD_ENABLE_DEBUG
RUN git clone https://github.com/libimobiledevice/libimobiledevice.git && \
    cd libimobiledevice && { [ -z "$LIBIMD_REF" ] || git checkout "$LIBIMD_REF"; } && \
    patch -p1 < /build/patches/libimobiledevice-backup-activity-records.patch && \
    patch -p1 < /build/patches/libimobiledevice-mobilebackup2-hello-cleanup.patch && \
    patch -p1 < /build/patches/libimobiledevice-backup-client-initialization.patch && \
    patch -p1 < /build/patches/libimobiledevice-backup-handshake-diagnostics.patch && \
    case "${LIBIMD_ENABLE_DEBUG:-0}" in \
        0) ./autogen.sh --without-cython ;; \
        1) ./autogen.sh --without-cython --enable-debug ;; \
        *) echo "Invalid LIBIMD_ENABLE_DEBUG: ${LIBIMD_ENABLE_DEBUG}" >&2; exit 1 ;; \
    esac && \
    make && \
    make install

# 验证活动报告、服务初始化与底层握手诊断的真实 C 调用顺序：模拟协议 I/O，无需设备或网络。
COPY tools/backup_activity_test.c /build/iosbk-tools/backup_activity_test.c
COPY tools/backup_handshake_test.c /build/iosbk-tools/backup_handshake_test.c
COPY tools/backup_handshake_library_test.c /build/iosbk-tools/backup_handshake_library_test.c
RUN cc -DHAVE_CONFIG_H -I/build/libimobiledevice -I/build/libimobiledevice/tools \
        -I/build/libimobiledevice/include -I/build/libimobiledevice/common \
        /build/iosbk-tools/backup_activity_test.c -o /build/iosbk-tools/backup_activity_test \
        $(pkg-config --cflags --libs libimobiledevice-1.0 libimobiledevice-glue-1.0 libplist-2.0) && \
    LD_LIBRARY_PATH=/usr/local/lib /build/iosbk-tools/backup_activity_test && \
    cc -DHAVE_CONFIG_H -I/build/libimobiledevice -I/build/libimobiledevice/tools \
        -I/build/libimobiledevice/include -I/build/libimobiledevice/common \
        /build/iosbk-tools/backup_handshake_test.c -o /build/iosbk-tools/backup_handshake_test \
        $(pkg-config --cflags --libs libimobiledevice-1.0 libimobiledevice-glue-1.0 libplist-2.0) && \
    LD_LIBRARY_PATH=/usr/local/lib /build/iosbk-tools/backup_handshake_test && \
    cc -DHAVE_CONFIG_H -I/build/libimobiledevice -I/build/libimobiledevice/src \
        -I/build/libimobiledevice/include -I/build/libimobiledevice/common \
        /build/iosbk-tools/backup_handshake_library_test.c -o /build/iosbk-tools/backup_handshake_library_test \
        $(pkg-config --cflags openssl) $(pkg-config --cflags --libs libplist-2.0) && \
    LD_LIBRARY_PATH=/usr/local/lib /build/iosbk-tools/backup_handshake_library_test

# 独立 Wireless Sync Power Assertion 诊断工具。协议/TLS/长度帧复用锁定版
# libimobiledevice 的 public property_list_service API；先运行纯请求构造测试再安装工具。
COPY tools/ideviceassertion_protocol.h /build/iosbk-tools/ideviceassertion_protocol.h
COPY tools/ideviceassertion_protocol.c /build/iosbk-tools/ideviceassertion_protocol.c
COPY tools/ideviceassertion_protocol_test.c /build/iosbk-tools/ideviceassertion_protocol_test.c
COPY tools/ideviceassertion.c /build/iosbk-tools/ideviceassertion.c
RUN cd /build/iosbk-tools && \
    cc -std=c11 -Wall -Wextra -Werror \
        ideviceassertion_protocol.c ideviceassertion_protocol_test.c \
        -o ideviceassertion_protocol_test \
        $(pkg-config --cflags --libs libplist-2.0) -lm && \
    LD_LIBRARY_PATH=/usr/local/lib ./ideviceassertion_protocol_test && \
    cc -std=c11 -Wall -Wextra -Werror \
        ideviceassertion_protocol.c ideviceassertion.c \
        -o /usr/local/bin/ideviceassertion \
        $(pkg-config --cflags --libs libimobiledevice-1.0 libplist-2.0)

COPY tools/idevice_wifi_sync.c /build/iosbk-tools/idevice_wifi_sync.c
RUN cd /build/iosbk-tools && \
    cc -std=c11 -Wall -Wextra -Werror \
        idevice_wifi_sync.c \
        -o /usr/local/bin/idevice_wifi_sync \
        $(pkg-config --cflags --libs libimobiledevice-1.0 libplist-2.0)

# 官方 libimobiledevice/usbmuxd（USB 守护进程，--without-preflight 交由 Go 统一配对闭环）
# 版本化补丁：保留宿主 /var/lib/lockdown 目录权限、进程级 umask(0077) 与 0600 原子写入配对记录。
COPY third_party/patches/usbmuxd/lockdown-private-permissions-and-atomic-write.patch /build/patches/usbmuxd-lockdown-private-permissions-and-atomic-write.patch
COPY third_party/licenses/GPL-3.0.txt /build/licenses/GPL-3.0.txt
COPY tools/usbmuxd_conf_test.c /build/iosbk-tools/usbmuxd_conf_test.c
ARG USBMUXD_REF
RUN set -eu; \
    printf '%s\n' "$USBMUXD_REF" | grep -Eq '^[0-9a-f]{40}$' || { echo "USBMUXD_REF must be a 40-char commit SHA: ${USBMUXD_REF}" >&2; exit 1; }; \
    git clone https://github.com/libimobiledevice/usbmuxd.git && \
    cd usbmuxd && \
    git checkout --detach "$USBMUXD_REF" && \
    test "$(git rev-parse HEAD)" = "$USBMUXD_REF" && \
    cmp -s COPYING.GPLv3 /build/licenses/GPL-3.0.txt || { echo "GPL-3.0.txt does not match pinned upstream usbmuxd COPYING.GPLv3" >&2; exit 1; }; \
    patch -p1 < /build/patches/usbmuxd-lockdown-private-permissions-and-atomic-write.patch && \
    ./autogen.sh --enable-option-checking=fatal --without-systemd --without-udev --without-preflight && \
    make && \
    make install && \
    cc -std=gnu11 -D_GNU_SOURCE -Wall -Wextra -Werror -DHAVE_CONFIG_H \
        -I/build/usbmuxd -I/build/usbmuxd/src \
        /build/iosbk-tools/usbmuxd_conf_test.c \
        /build/usbmuxd/src/conf.c \
        /build/usbmuxd/src/log.c \
        -o /build/iosbk-tools/usbmuxd_conf_test \
        $(pkg-config --cflags --libs libimobiledevice-glue-1.0 libplist-2.0) && \
    LD_LIBRARY_PATH=/usr/local/lib /build/iosbk-tools/usbmuxd_conf_test

# -----------------------------------------------------------------------------
# Stage 2: netmuxd(Rust 源码编译, Wi-Fi/跨子网, 纯 Rust mdns-sd 无 avahi)
# -----------------------------------------------------------------------------
# rust:bookworm 与所有 debian:bookworm 阶段同代 → glibc 一致, netmuxd 二进制可混入同一
# scratch 运行时。三处 Debian 基础镜像与此 rust 镜像必须保持同一 Debian 代号。
FROM rust:bookworm@sha256:14bc9c5966e7b3a385794b3d5389a8765668342025fbcc7b2e3d2866ac4bd8c3 AS netmuxd-builder

ENV CARGO_HTTP_TIMEOUT=600
ENV CARGO_HTTP_LOW_SPEED_LIMIT=1

# cmake 给 aws-lc-sys(idevice→rustls→aws-lc 链需要, rust 镜像默认无 cmake)。直连, 无镜像。
RUN apt-get update && apt-get install -y \
    pkg-config libssl-dev git cmake patch jq \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /build
COPY third_party/patches/netmuxd/observability.patch /build/patches/netmuxd-observability.patch
COPY third_party/patches/netmuxd/heartbeat-reconnect-after-sleep.patch /build/patches/netmuxd-heartbeat-reconnect-after-sleep.patch
COPY third_party/patches/netmuxd/restore-helper-binaries.patch /build/patches/netmuxd-restore-helper-binaries.patch
COPY third_party/components.lock.json /build/iosbackup-lock/components.lock.json
COPY third_party/netmuxd-cargo-licenses.tsv /build/iosbackup-lock/netmuxd-cargo-licenses.tsv
COPY third_party/cargo-license-fallbacks.tsv /build/iosbackup-lock/cargo-license-fallbacks.tsv
COPY third_party/cargo-license-fallbacks/ /build/iosbackup-lock/repository/third_party/cargo-license-fallbacks/
COPY third_party/licenses/ /build/iosbackup-lock/repository/third_party/licenses/
ARG NETMUXD_REF
RUN set -eu; \
    expected_ref=$(jq -er '.components[] | select(.name == "netmuxd") | .ref | select(test("^[0-9a-f]{40}$"))' /build/iosbackup-lock/components.lock.json); \
    expected_lock_sha=$(jq -er '.components[] | select(.name == "netmuxd") | .cargo_lock_sha256 | select(test("^[0-9a-f]{64}$"))' /build/iosbackup-lock/components.lock.json); \
    expected_count=$(jq -er '.components[] | select(.name == "netmuxd") | .cargo_resolved_packages | select(type == "number" and . > 0 and floor == .)' /build/iosbackup-lock/components.lock.json); \
    test "$NETMUXD_REF" = "$expected_ref"; \
    git clone https://github.com/jkcoxson/netmuxd.git && \
    cd netmuxd && git checkout "$expected_ref" && \
    actual_lock_sha=$(sha256sum Cargo.lock | awk '{print $1}'); \
    test "$actual_lock_sha" = "$expected_lock_sha" && \
    patch -p1 < /build/patches/netmuxd-observability.patch && \
    patch -p1 < /build/patches/netmuxd-heartbeat-reconnect-after-sleep.patch && \
    patch -p1 < /build/patches/netmuxd-restore-helper-binaries.patch && \
    cargo fetch --locked && \
    cargo metadata --locked --format-version 1 > /build/netmuxd-metadata.json
COPY scripts/collect_cargo_licenses.sh /build/iosbackup-lock/collect_cargo_licenses.sh
RUN set -eu; \
    expected_count=$(jq -er '.components[] | select(.name == "netmuxd") | .cargo_resolved_packages | select(type == "number" and . > 0 and floor == .)' /build/iosbackup-lock/components.lock.json); \
    expected_pinned=$(jq -er '.components[] | select(.name == "netmuxd") | .cargo_pinned_upstream_materials | select(type == "number" and . >= 0 and floor == .)' /build/iosbackup-lock/components.lock.json); \
    expected_metadata_only=$(jq -er '.components[] | select(.name == "netmuxd") | .cargo_metadata_only_fallbacks | select(type == "number" and . >= 0 and floor == .)' /build/iosbackup-lock/components.lock.json); \
    /build/iosbackup-lock/collect_cargo_licenses.sh \
        --metadata /build/netmuxd-metadata.json \
        --lockfile /build/netmuxd/Cargo.lock \
        --inventory /build/iosbackup-lock/netmuxd-cargo-licenses.tsv \
        --fallback-registry /build/iosbackup-lock/cargo-license-fallbacks.tsv \
        --fallback-root /build/iosbackup-lock/repository \
        --canonical-license-map /build/iosbackup-lock/repository/third_party/licenses/spdx-license-map.tsv \
        --source-root /build/netmuxd \
        --cargo-root "${CARGO_HOME:-/usr/local/cargo}" \
        --expected-count "$expected_count" \
        --expected-metadata-only-fallback-count "$expected_metadata_only" \
        --output /build/netmuxd-cargo-attribution; \
    grep -Fxq "pinned_upstream_material_count=$expected_pinned" /build/netmuxd-cargo-attribution/EVIDENCE.env; \
    grep -Fxq "metadata_only_fallback_count=$expected_metadata_only" /build/netmuxd-cargo-attribution/EVIDENCE.env; \
    awk -F '\t' '$2 == "plist-macro" && $3 == "0.1.6" && $6 ~ /MIT[.]txt@canonical-spdx/ { found++ } END { exit found != 1 }' /build/netmuxd-cargo-attribution/packages.tsv; \
    cd /build/netmuxd-cargo-attribution; \
    sha256sum -c SHA256SUMS >/dev/null
RUN cd /build/netmuxd && cargo build --release --locked
# 产物: /build/netmuxd/target/release/{netmuxd, add_device, passthrough}

# -----------------------------------------------------------------------------
# Stage 3: Go builder
# -----------------------------------------------------------------------------
FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS go-builder

WORKDIR /app

# Copy go mod files
COPY go.mod go.sum ./

# Download dependencies
RUN go mod download

# Copy the command and internal packages, including embedded UI assets.
COPY cmd/ ./cmd/
COPY internal/ ./internal/

# Build Go application with CGO disabled for cross-platform compatibility
ENV CGO_ENABLED=0
ARG TARGETOS
ARG TARGETARCH

ARG IOSBK_VERSION
ARG IOSBK_BUILD_DATE
ARG IOSBK_COMMIT
ARG IOSBK_SOURCE_URL
RUN test -n "${IOSBK_BUILD_DATE}" \
    && test -n "${IOSBK_COMMIT}" \
    && test "${IOSBK_COMMIT}" != "unknown" \
    && test -n "${IOSBK_SOURCE_URL}" \
    && case "${IOSBK_SOURCE_URL}" in *OWNER*|*REPO*) exit 1;; esac \
    && test -n "${IOSBK_VERSION}" \
    && GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build -trimpath -ldflags="-w -s -X iosbackup/internal/buildinfo.Version=${IOSBK_VERSION} -X iosbackup/internal/buildinfo.BuildDate=${IOSBK_BUILD_DATE} -X iosbackup/internal/buildinfo.Commit=${IOSBK_COMMIT} -X iosbackup/internal/buildinfo.SourceURL=${IOSBK_SOURCE_URL}" -o iosbackup ./cmd/iosbackup

# -----------------------------------------------------------------------------
# Stage 4: Dependency analyzer(ldd 收集所有二进制的运行时 .so)
# -----------------------------------------------------------------------------
# 同样钉 bookworm：收集的 .so 必须与 builder/netmuxd-builder 同代
FROM debian:bookworm@sha256:813017f3d62be4b5891a7acca6a01bdcd4b8513daa81b1ab99d3a50385b26931 AS deps-analyzer

ARG TARGETARCH

# Install ldd and other tools
RUN apt-get update && \
    apt-get install -y --fix-missing --no-install-recommends \
    file \
    binutils \
    sqlite3 \
    && apt-get clean && rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*

# Copy built binaries and libraries from builder
COPY --from=builder /usr/local/bin /usr/local/bin
COPY --from=builder /usr/local/sbin /usr/local/sbin
COPY --from=builder /usr/local/lib /usr/local/lib
COPY --from=builder /lib /lib
COPY --from=builder /usr/lib /usr/lib

# 裁剪未使用的 C++ binding (libplist++)，消除对 libstdc++.so.6 的运行时引入
RUN rm -f /usr/local/lib/libplist++-2.0.so*

# netmuxd 三个二进制(同 bookworm glibc, 可与 C 栈共用一个 scratch)
COPY --from=netmuxd-builder /build/netmuxd/target/release/netmuxd     /usr/local/bin/netmuxd
COPY --from=netmuxd-builder /build/netmuxd/target/release/add_device  /usr/local/bin/add_device
COPY --from=netmuxd-builder /build/netmuxd/target/release/passthrough /usr/local/bin/passthrough

# Collect all required binaries (strict: missing core binary fails the build)
RUN mkdir -p /collected/bin /collected/lib /collected/usr/lib && \
    cp \
    /usr/local/bin/idevice_id \
    /usr/local/bin/ideviceinfo \
    /usr/local/bin/idevicepair \
    /usr/local/bin/idevicebackup2 \
    /usr/local/bin/ideviceassertion \
    /usr/local/bin/idevice_wifi_sync \
    /usr/local/bin/iproxy \
    /usr/local/sbin/usbmuxd \
    /usr/bin/sqlite3 \
    /usr/local/bin/plistutil \
    /usr/local/bin/netmuxd \
    /usr/local/bin/add_device \
    /usr/local/bin/passthrough \
    /collected/bin/

# Collect runtime shared library dependencies recursively (final closure is verified in runtime-verify)
RUN set -eu; \
    processed=/tmp/processed_libs; : > "$processed"; \
    copy_lib_deps() { \
        local lib="$1" base; \
        base=$(basename "$lib"); \
        grep -Fxq "$lib" "$processed" && return 0; \
        if [ -f "$lib" ] && [ ! -f "/collected/lib/$base" ]; then \
            cp -L "$lib" "/collected/lib/$base"; \
            printf '%s\n' "$lib" >> "$processed"; \
            ldd "$lib" 2>/dev/null | awk '/=>/ && $3 ~ /^\// { print $3 }' | while read -r dep; do \
                [ -f "$dep" ] && copy_lib_deps "$dep"; \
            done; \
        fi; \
    }; \
    for bin in /collected/bin/*; do \
        [ -f "$bin" ] || continue; \
        ldd "$bin" 2>/dev/null | awk '/=>/ && $3 ~ /^\// { print $3 }' | while read -r dep; do \
            [ -f "$dep" ] && copy_lib_deps "$dep"; \
        done; \
    done; \
    find /usr/local/lib -maxdepth 2 -name '*.so*' 2>/dev/null | while read -r lib; do \
        copy_lib_deps "$lib"; \
    done; \
    for lib in libc.so.6 libm.so.6 libpthread.so.0 libdl.so.2 librt.so.1 libssl.so.3 libcrypto.so.3 libz.so.1 libgcc_s.so.1; do \
        found=$(find /lib /usr/lib -name "$lib" 2>/dev/null | head -n 1 || true); \
        [ -n "$found" ] && copy_lib_deps "$found"; \
    done

# The collector historically handled x86_64 only. Require the target loader so
# an image cannot build successfully with unusable dynamically linked tools.
RUN case "${TARGETARCH}" in \
        amd64) loader=/lib64/ld-linux-x86-64.so.2 ;; \
        arm64) loader=/lib/ld-linux-aarch64.so.1 ;; \
        *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && test -f "${loader}" \
    && cp -L "${loader}" /collected/lib/

# -----------------------------------------------------------------------------
# Stage 5: Prepare final filesystem
# -----------------------------------------------------------------------------
FROM debian:bookworm-slim@sha256:abd67ffcfa541b485a3dff59865ab629aa048a6c613e639d36e7456b0b229241 AS final-prep

# Install minimal runtime dependencies
RUN apt-get update && \
    apt-get install -y --fix-missing --no-install-recommends \
    ca-certificates \
    && apt-get clean && rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*

# Create directory structure
# /configs 与 /var/lib/lockdown 严格 0700（防空卷继承 0755 破坏私密目录契约）；
# /var/run 与 /tmp 设 1777；移除未使用的 /final/backup。
# 注意：镜像内目录权限仅影响未挂载的内置路径或首次初始化的空 Docker 命名卷；
# 宿主机 bind mount 不会继承镜像属主，运行 :nonroot（10001:10001）时须由宿主机提前授权目录属主。
RUN mkdir -p /final/usr/local/bin \
    /final/usr/local/lib \
    /final/lib \
    /final/lib64 \
    /final/etc/ssl/certs \
    /final/usr/share/licenses/iosbackup/third_party \
    /final/etc \
    /final/app \
    /final/configs \
    /final/backups \
    /final/var/lib/lockdown \
    /final/var/run \
    /final/tmp \
    && chmod 0700 /final/configs /final/var/lib/lockdown \
    && chmod 0755 /final/backups \
    && chmod 1777 /final/var/run /final/tmp

# Copy binaries and libraries from deps-analyzer
COPY --from=deps-analyzer /collected/bin/* /final/usr/local/bin/
COPY --from=deps-analyzer /collected/lib/* /final/usr/local/lib/

# Copy Go application (templates are embedded, no need to copy template files)
COPY --from=go-builder /app/iosbackup /final/app/iosbackup
COPY LICENSE NOTICE THIRD_PARTY_NOTICES.md /final/usr/share/licenses/iosbackup/
COPY third_party/licenses/ /final/usr/share/licenses/iosbackup/third_party/
COPY third_party/netmuxd-cargo-licenses.tsv /final/usr/share/licenses/iosbackup/third_party/
COPY --from=netmuxd-builder /build/netmuxd-cargo-attribution/ /final/usr/share/licenses/iosbackup/third_party/netmuxd-cargo/
COPY --from=deps-analyzer /usr/share/doc/sqlite3/copyright /final/usr/share/licenses/iosbackup/third_party/sqlite3-debian-copyright

# Create essential system files (含 non-root 运行身份 iosbackup:10001，HOME=/nonexistent)
RUN printf 'root:x:0:0:root:/root:/sbin/nologin\niosbackup:x:10001:10001:iosbackup:/nonexistent:/sbin/nologin\n' > /final/etc/passwd && \
    printf 'root:x:0:\niosbackup:x:10001:\n' > /final/etc/group && \
    chmod 0644 /final/etc/passwd /final/etc/group

# Create nsswitch.conf
RUN echo "hosts: files dns" > /final/etc/nsswitch.conf

# Copy CA certificates
RUN cp /etc/ssl/certs/ca-certificates.crt /final/etc/ssl/certs/ca-certificates.crt

# OpenSSL3 兼容 cnf: 放宽设备 TLS 的弱签名/seclevel(网络 lockdown 握手在 OpenSSL3 上常因
# "ca md too weak"/seclevel 失败)。**不设全局 ENV OPENSSL_CONF** —— 仅由 Go 侧对 idevice*
# 设备命令注入 OPENSSL_CONF=/etc/ssl/iosbk-openssl.cnf, 不影响 netmuxd 等其它进程。
RUN printf '%s\n' \
    'openssl_conf = openssl_init' \
    '[openssl_init]' \
    'ssl_conf = ssl_sect' \
    '[ssl_sect]' \
    'system_default = sysdef' \
    '[sysdef]' \
    'Options = UnsafeLegacyRenegotiation' \
    'CipherString = DEFAULT@SECLEVEL=0' \
    > /final/etc/ssl/iosbk-openssl.cnf

# Copy the dynamic linker to the interpreter path encoded in target binaries.
ARG TARGETARCH
RUN case "${TARGETARCH}" in \
        amd64) source=/final/usr/local/lib/ld-linux-x86-64.so.2; target=/final/lib64/ld-linux-x86-64.so.2 ;; \
        arm64) source=/final/usr/local/lib/ld-linux-aarch64.so.1; target=/final/lib/ld-linux-aarch64.so.1 ;; \
        *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && test -f "${source}" \
    && cp "${source}" "${target}"

# -----------------------------------------------------------------------------
# Stage 5b: Runtime verification (mandatory gate before final scratch image)
# -----------------------------------------------------------------------------
FROM final-prep AS runtime-verify

ARG TARGETARCH
RUN set -eu; \
    case "${TARGETARCH}" in \
        amd64) loader=/lib64/ld-linux-x86-64.so.2 ;; \
        arm64) loader=/lib/ld-linux-aarch64.so.1 ;; \
        *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    for bin in idevice_id ideviceinfo idevicepair idevicebackup2 ideviceassertion idevice_wifi_sync iproxy usbmuxd sqlite3 plistutil netmuxd add_device passthrough; do \
        test -x "/final/usr/local/bin/${bin}" || { echo "missing binary: ${bin}" >&2; exit 1; }; \
        out=$(chroot /final "${loader}" --library-path /usr/local/lib:/usr/lib:/lib --list "/usr/local/bin/${bin}" 2>&1); \
        if printf '%s\n' "${out}" | grep -q 'not found'; then \
            echo "missing runtime library for ${bin}:" >&2; \
            printf '%s\n' "${out}" >&2; \
            exit 1; \
        fi; \
    done; \
    for forbidden in libgeneral.so libplist++-2.0.so libstdc++.so.6; do \
        if find /final/usr/local/lib /final/lib /final/lib64 -name "${forbidden}*" 2>/dev/null | grep -q .; then \
            echo "forbidden library present in /final: ${forbidden}" >&2; \
            exit 1; \
        fi; \
    done; \
    usbmuxd_ver=$(LD_LIBRARY_PATH=/usr/local/lib:/usr/lib:/lib chroot /final /usr/local/bin/usbmuxd -V 2>&1); \
    printf '%s\n' "${usbmuxd_ver}" | grep -Eq '^usbmuxd [0-9]' || { echo "unexpected usbmuxd -V output: ${usbmuxd_ver}" >&2; exit 1; }; \
    usbmuxd_p_ver=$(LD_LIBRARY_PATH=/usr/local/lib:/usr/lib:/lib chroot /final /usr/local/bin/usbmuxd -p -V 2>&1); \
    printf '%s\n' "${usbmuxd_p_ver}" | grep -Eq '^usbmuxd [0-9]' || { echo "usbmuxd failed to accept -p flag: ${usbmuxd_p_ver}" >&2; exit 1; }; \
    test ! -e /final/backup; \
    test "$(stat -c '%a' /final/configs)" = "700"; \
    test "$(stat -c '%a' /final/var/lib/lockdown)" = "700"; \
    test "$(stat -c '%a' /final/backups)" = "755"; \
    test "$(stat -c '%a' /final/tmp)" = "1777"; \
    test "$(stat -c '%a' /final/var/run)" = "1777"; \
    grep -Fxq 'iosbackup:x:10001:10001:iosbackup:/nonexistent:/sbin/nologin' /final/etc/passwd; \
    grep -Fxq 'iosbackup:x:10001:' /final/etc/group; \
    app_ver=$(chroot --userspec=10001:10001 /final /app/iosbackup --version 2>&1); \
    test -n "${app_ver}" || { echo "nonroot /app/iosbackup --version produced empty output" >&2; exit 1; }; \
    # 注：-V 仅校验 usbmuxd 对 -p/-P 参数的解析，不实际写 pidfile；真实 pidfile 创建与锁由 Go 单测验证。
    usbmuxd_pid_ver=$(LD_LIBRARY_PATH=/usr/local/lib:/usr/lib:/lib chroot --userspec=10001:10001 /final /usr/local/bin/usbmuxd -p -P /tmp/verify-usbmuxd.pid -V 2>&1); \
    printf '%s\n' "${usbmuxd_pid_ver}" | grep -Eq '^usbmuxd [0-9]' || { echo "usbmuxd failed to accept -p -P flags under uid 10001: ${usbmuxd_pid_ver}" >&2; exit 1; }; \
    test -s /final/usr/share/licenses/iosbackup/third_party/LGPL-2.1.txt; \
    test ! -e /final/usr/share/licenses/iosbackup/third_party/LGPL-3.0.txt; \
    printf '%s\n' \
        '8ceb4b9ee5adedde47b31e975c1d90c73ad27b6b165a1dcd80c7c545eb65b903  /final/usr/share/licenses/iosbackup/third_party/GPL-3.0.txt' \
        | sha256sum -c - >/dev/null

# 准备 :nonroot 专用持久化目录属主（10001:10001），供匿名卷或首次初始化的空命名卷继承；
# 必须在宣告 VOLUME 之前复制进 nonroot 阶段，避免 Docker VOLUME 不可变性丢弃属主变更。
RUN mkdir -p /nonroot-dirs/configs /nonroot-dirs/backups /nonroot-dirs/var/lib/lockdown \
    && chmod 0755 /nonroot-dirs/var /nonroot-dirs/var/lib /nonroot-dirs/backups \
    && chmod 0700 /nonroot-dirs/configs /nonroot-dirs/var/lib/lockdown \
    && chown 10001:10001 /nonroot-dirs/configs /nonroot-dirs/backups /nonroot-dirs/var/lib/lockdown \
    && test "$(stat -c '%u:%g %a' /nonroot-dirs/configs)" = "10001:10001 700" \
    && test "$(stat -c '%u:%g %a' /nonroot-dirs/var/lib/lockdown)" = "10001:10001 700" \
    && test "$(stat -c '%u:%g %a' /nonroot-dirs/backups)" = "10001:10001 755"

# -----------------------------------------------------------------------------
# Stage 6: Final runtime image
# -----------------------------------------------------------------------------
FROM scratch AS runtime

ARG IOSBK_VERSION
ARG IOSBK_BUILD_DATE
ARG IOSBK_COMMIT
ARG IOSBK_SOURCE_URL

LABEL org.opencontainers.image.title="iOS Backup" \
    org.opencontainers.image.version="${IOSBK_VERSION}" \
    org.opencontainers.image.created="${IOSBK_BUILD_DATE}T00:00:00Z" \
    org.opencontainers.image.revision="${IOSBK_COMMIT}" \
    org.opencontainers.image.source="${IOSBK_SOURCE_URL}" \
    org.opencontainers.image.licenses="AGPL-3.0-only"

# Copy the complete verified filesystem from runtime-verify stage
COPY --from=runtime-verify /final/ /

# Set environment variables
ENV PATH="/usr/local/bin:/usr/bin:/bin"
ENV LD_LIBRARY_PATH="/usr/local/lib:/usr/lib:/lib"
ENV SSL_CERT_FILE="/etc/ssl/certs/ca-certificates.crt"
ENV SSL_CERT_DIR="/etc/ssl/certs"
ENV HOME="/nonexistent"
ENV TMPDIR="/tmp"
ENV SQLITE_TMPDIR="/tmp"
ENV LOG_LEVEL="WARN"
ENV PORT="8080"

# Working directory
WORKDIR /app

# Expose port
EXPOSE ${PORT}

# Start command
ENTRYPOINT ["/app/iosbackup"]

# 非 Root 运行目标（置前于默认 final 目标，复用完全一致的 runtime rootfs）。
# 镜像内持久化目录属主为 10001:10001（匿名卷与空命名卷开箱可用）；
# 宿主机 bind mount 不会继承镜像内置属主，部署前须将挂载目录授权给运行 UID/GID（默认 10001:10001）。
FROM runtime AS nonroot
COPY --from=runtime-verify /nonroot-dirs/ /
USER 10001:10001
# /var/lib/lockdown: usbmuxd 与 netmuxd 都从此读配对记录, 必须持久化(否则重建容器丢配对)
VOLUME ["/backups"]
VOLUME ["/configs"]
VOLUME ["/var/lib/lockdown"]

# 仅供显式测试目标：在最终 scratch 文件系统中验证动态库闭包和真实工具行为。
FROM go-builder AS index-test-builder
RUN GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go test -c -o /app/index-tools.test ./internal/app

FROM runtime AS index-tools-test
COPY --from=index-test-builder /app/index-tools.test /index-tools.test
ENV IOSBK_TEST_SQLITE3="/usr/local/bin/sqlite3" IOSBK_TEST_PLISTUTIL="/usr/local/bin/plistutil"
RUN ["/index-tools.test", "-test.run", "^TestBackupIndex(SQLiteToolIntegration|PlistToolIntegration|SQLiteRejectsCommittedWAL)$", "-test.v"]

# 默认发布目标仍保持 USER 0:0 与既有运行时行为（对外零破坏），不携带测试程序或测试环境变量。
FROM runtime AS final
# /var/lib/lockdown: usbmuxd 与 netmuxd 都从此读配对记录, 必须持久化(否则重建容器丢配对)
VOLUME ["/backups"]
VOLUME ["/configs"]
VOLUME ["/var/lib/lockdown"]
