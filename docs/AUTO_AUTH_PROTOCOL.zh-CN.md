# 通用自动授权 Webhook 协议 v1 规范

[English](AUTO_AUTH_PROTOCOL.md) · [解锁伴侣使用手册](manual/unlock-companion.zh-CN.md) · [操作手册](OPERATIONS.zh-CN.md)

本文档定义 `iosbackup` 服务端实现的**硬件无关通用自动授权 Webhook 协议 v1**。除官方 ESP32-C3/S3 蓝牙伴侣参考固件外，任何第三方接收端（如树莓派 Pico W、Linux USB/BLE HID Gadget、Home Assistant 中转服务等）只要按本规范实现接口与加密算法，即可直接接入。

## 1. 核心安全不变量

1. **服务端零锁屏密码留存**：`iosbackup` 绝不保存手机锁屏密码、`Share_A`、密文、Nonce、Tag、Wi-Fi 密码或蓝牙配对码。配对配置中若包含任何禁止字段，前后端均会直接拦截拒绝。
2. **拆钥零单点泄露（Split-Knowledge AES-256-GCM）**：
   - **硬件接收端（NVS / 安全存储）**：保存 `Share_A`（32 字节）、`salt`（32 字节）、`nonce`（12 字节）、`ciphertext`（64 字节固定填充密文）、`tag`（16 字节）、`device_id_hash`、`key_id`、`passcode_mode` 与 `K_hmac`。
   - **服务端（`secrets.enc`）**：仅加密保存 `Share_B`（32 字节）与 `K_hmac`（`whsec_...`）。
   - 仅在触发 `POST /v1/auth/unlock` 时，服务端通过 `X-IOSBK-Auth-Share` 请求头临时下发 `Share_B`；硬件端在内存中经 HKDF-SHA256 派生 `DEK` 解密密码并发送蓝牙按键后，立即擦除 `Share_B`、`DEK` 与明文缓冲区。
3. **NVS 优先 2 次硬熔断（防 iOS 10 次输错抹机）**：
   - 接收端必须在**发送任何按键之前**将 `fuse_count += 1`（达到 2 时同步置 `fuse_locked = true`）持久化落盘（`nvs_commit()` / `fsync()`）。
   - 只有收到 `iosbackup` 签名发出的 `POST /v1/auth/confirmed` 回执，才允许将 `fuse_count` 清零。
   - 一旦进入 `fuse_locked == true`，接收端必须对后续所有解锁请求返回 `423 Locked`，直到用户人工操作物理复位（如长按板载 `BOOT` 键 3 秒）。
4. **严格确认回执边界**：
   - 服务端仅在观测到**真实传输流量**（`sending` / `receiving` 且字节数 > 0）或**零增量瞬时备份确认成功**（`Backup Successful.`）时发出 `auth.confirmed`。
   - 协议握手异常（如 `ErrorCode 208` 锁屏失败）绝不会触发清零；服务端会立即对设备施加 6 小时冷却保护，发送 `POST /v1/auth/aborted` 并推送告警通知。

## 2. 传输层与网络白名单

- **默认传输**：局域网自签 HTTPS（设备端自动生成 ECDSA P-256 证书，服务端按叶子证书 SPKI SHA-256 钉扎：`tls_mode: "pinned_spki"`，`spki_sha256: "sha256:<StdBase64>"`）。也兼容系统 CA 证书（`tls_mode: "system_ca"`）。
- **明文 HTTP 显式确认**：默认拒绝明文 HTTP；仅在隔离局域网中由管理员显式勾选允许（`allow_insecure_http: true`、`tls_mode: "none"`）且目标 IP 位于白名单私网段内时放行。
- **SSRF 与 DNS 重绑定防护**：
  - 禁止 `.local` mDNS 域名、回环地址（`127.0.0.0/8`、`::1`）、链路本地地址（`169.254.0.0/16`、`fe80::/10`）、组播地址以及 HTTP `3xx` 重定向。
  - 私网出口白名单由 `IOSBK_AUTOAUTH_ALLOW_CIDRS` 控制（未设置时继承 `IOSBK_WEBHOOK_ALLOW_CIDRS`）。
  - 域名解析返回多 IP 时任一 IP 违规即整组拒绝（fail-closed），拨号直接使用已校验的 IP 字面量。
  - 响应体上限固定为 8 KiB。

## 3. 签名鉴权与防重放

所有请求均携带以下请求头：

| 请求头 | 说明 |
|---|---|
| `X-IOSBK-Protocol-Version` | 固定为 `1` |
| `webhook-id` | 全局唯一消息 ID（`msg_<32位十六进制>`） |
| `webhook-timestamp` | Unix 秒级时间戳整数字符串 |
| `webhook-signature` | Standard Webhooks v1.0.0 签名：`v1,<StdBase64(HMAC-SHA256(key, id + "." + ts + "." + raw_body))>`（双密钥轮换时以空格分隔） |
| `X-IOSBK-Auth-Share` | **仅限 `POST /v1/auth/unlock`**：`v1,<StdBase64(Share_B)>` |

支持两种防重放模式：

- **`challenge`（默认，免 NTP）**：调用 `unlock` / `confirmed` / `aborted` 前先请求 `POST /v1/auth/challenge` 获取一次性 16 字节 Base64 随机数（15 秒有效，首次校验原子消费），可在断外网、无 RTC 电池的 IoT VLAN 稳定工作。
- **`timestamp`**：接收端校验 `|now - webhook-timestamp| <= 30s` 并去重缓存 `webhook-id` 60 秒。

## 4. 接口定义

### `GET /v1/status`（只读健康探针）

严禁携带 `X-IOSBK-Auth-Share`，接收端严禁在此接口发送任何按键。

```json
{
  "protocol_version": 1,
  "receiver": "esp32c3-ble-hid",
  "firmware_version": "1.0.0",
  "replay_mode": "challenge",
  "ble_bonded": true,
  "ble_connected": true,
  "ble_encrypted": true,
  "nvs_hmac_encrypted": true,
  "devices": [
    {
      "device_id_hash": "sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72",
      "key_id": "k1",
      "passcode_mode": "numeric_6",
      "fuse_count": 0,
      "fuse_max": 2,
      "fuse_locked": false
    }
  ]
}
```

### `POST /v1/auth/challenge`

请求：`{"device_id_hash":"sha256:..."}`  
响应（`200 OK`）：`{"challenge":"<StdBase64 16B>","expires_in_sec":15}`

### `POST /v1/auth/unlock`

服务端严格执行单次派发（`max_attempts = 1`）；仅在收到 `401` 且 `error_code == "challenge_expired"` 时自动续一次 challenge 重试。

请求头必须包含 `X-IOSBK-Auth-Share: v1,<StdBase64(Share_B)>`。

```json
{
  "event": "auth.request",
  "protocol_version": 1,
  "challenge": "8PHy8/T19vf4+fr7/P3+/w==",
  "job_id": "job-20261226-01",
  "device_id_hash": "sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72",
  "key_id": "k1",
  "trigger_mode": "automatic",
  "authorization_timeout_sec": 300
}
```

典型状态码：
- `200 OK`：`{"status":"accepted","job_id":"...","keystrokes_sent":true,"fuse_count":1,"fuse_max":2,"confirm_window_sec":30}`
- `423 Locked`：`{"error_code":"fuse_locked","fuse_count":2,"fuse_max":2,"fuse_locked":true}`
- `429 Too Many Requests`：可选返回 `Retry-After` 秒数
- `502 Bad Gateway`：`{"error_code":"ble_not_ready"}`（未发出任何按键时不应累加 `fuse_count`）

### `POST /v1/auth/confirmed`

授权通过回执，接收端将对应 `device_id_hash` 的 `fuse_count` 清零（已永久熔断锁定状态除外）。`trigger` 取值为 `"transfer_started"` 或 `"backup_completed"`。

### `POST /v1/auth/aborted`

备份在未确认状态下失败时发出，接收端保留当前熔断计数并返回最新熔断状态。

## 5. 拆钥加密规格与规范测试向量 #1

- **设备标识**：`device_id_hash = "sha256:" + 小写十六进制(SHA-256(UTF8(UDID)))`
- **密钥派生**：`DEK = HKDF-SHA256(ikm = Share_A || Share_B, salt = 32字节salt, info = "iosbackup-autoauth-v1:dek:" + device_id_hash + ":" + key_id, length = 32)`
- **64 字节固定填充明文块**：`[1字节长度(4..63)] || UTF8(锁屏密码) || [补 0x00 至 64 字节]`
- **认证加密**：`AES-256-GCM(key = DEK, nonce = 12字节nonce, plaintext = 64字节明文块, aad = "iosbackup-autoauth-v1|aad|" + device_id_hash + "|" + passcode_mode + "|" + key_id)`

### 逐字节对齐测试向量 #1

| 字段 | 规范值 |
|---|---|
| `device_udid` | `demo-iphone-rfc17-vector-01` |
| `device_id_hash` | `sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72` |
| `key_id` | `k1` |
| `passcode_mode` | `numeric_6` |
| `passcode` | `246810` |
| `Share_A` (hex) | `000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f` |
| `Share_B` (hex) | `202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f` |
| `salt` (hex, 32 B) | `a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf` |
| `nonce` (hex, 12 B) | `c0c1c2c3c4c5c6c7c8c9cacb` |
| `DEK` (hex) | `dc0b3dec40d4114b302ff973ef1f5eb57400682a58ff418a0b865f8dfc6ea217` |
| `ciphertext_b64` | `5BMCnPMzjprucU/oNlSa87GwEOm4ZQ9OMmTumI59Y67pd96+cA8PM5d33/JZSKkjEpWGkjzBzJPRveOt+ywlbQ==` |
| `tag_b64` | `+6HVOUuhmqcMixbMUZu5SQ==` |

## 6. 脱敏配对配置包结构

在「设置 → 解锁伴侣」页面直接粘贴以下配对包 JSON（请将 `192.168.1.42` 替换为实际伴侣局域网 IP）：

```json
{
  "schema_version": 1,
  "receiver": "esp32c3-ble-hid",
  "endpoint": "https://192.168.1.42:8443",
  "tls_mode": "pinned_spki",
  "spki_sha256": "sha256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=",
  "replay_mode": "challenge",
  "device_id_hash": "sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72",
  "key_id": "k1",
  "passcode_mode": "numeric_6",
  "share_b": "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=",
  "hmac_secret": "whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8="
}
```

若直接调用 HTTP 接口 `POST /api/auto-auth/devices/{udid}/import`，需在外层包裹 `bundle` 并显式确认风险：

```json
{
  "bundle": { "...": "上方配对包内容" },
  "risk_acknowledged": true
}
```

任何层级的禁止键名（`passcode`、`pin`、`password`、`share_a`、`ct`、`ciphertext`、`tag`、`nonce`、`salt`、`wifi_pass`、`ble_passkey`、`private_key`）都会被拦截拒绝。
