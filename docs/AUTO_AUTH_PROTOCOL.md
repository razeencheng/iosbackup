# Universal Auto-Authorization Webhook Protocol v1

[简体中文](AUTO_AUTH_PROTOCOL.zh-CN.md) · [Unlock Companion Manual](manual/unlock-companion.md) · [Operations Manual](OPERATIONS.md)

This document specifies the **hardware-agnostic Auto-Authorization Webhook Protocol v1** implemented by `iosbackup`. Any third-party receiver—ESP32-C3/S3 BLE HID boards, Raspberry Pi Pico W, Linux USB/BLE HID gadgets, or Home Assistant bridges—can interoperate with `iosbackup` by implementing this specification.

## 1. Security Invariants

1. **Zero passcode on server**: `iosbackup` never stores the iPhone lockscreen passcode, `Share_A`, ciphertext, nonce, tag, Wi-Fi password, or BLE pairing passkey. Any pairing bundle containing forbidden secret keys is rejected on both client and server.
2. **Split-Knowledge AES-256-GCM**:
   - **Receiver (NVS / secure storage)**: stores `Share_A` (32 B), `salt` (32 B), `nonce` (12 B), `ciphertext` (64 B fixed-padded block), `tag` (16 B), `device_id_hash`, `key_id`, `passcode_mode`, and `K_hmac`.
   - **Server (`secrets.enc`)**: stores only `Share_B` (32 B) and `K_hmac` (`whsec_...`).
   - At unlock time, the server sends `Share_B` **only** on `POST /v1/auth/unlock` in the `X-IOSBK-Auth-Share` header. The receiver derives `DEK` in RAM, decrypts the passcode, sends HID keystrokes, and immediately zeroizes `Share_B`, `DEK`, and plaintext buffers.
3. **NVS-First 2-Attempt Hardware Fuse**:
   - Before emitting any HID keystroke, the receiver MUST persist `fuse_count += 1` (and `fuse_locked = true` when `fuse_count >= 2`) to non-volatile storage (`nvs_commit()` / `fsync()`).
   - Only a signed `POST /v1/auth/confirmed` callback from `iosbackup` resets `fuse_count` to `0`.
   - Once `fuse_locked == true`, the receiver MUST reject all subsequent unlock requests with HTTP `423 Locked` until a physical reset action (such as holding `BOOT` for 3 seconds) is performed on the hardware.
4. **Strict Confirmation Trigger**:
   - `iosbackup` sends `auth.confirmed` **only** when real backup transfer starts (`sending`/`receiving` bytes > 0) or when a zero-delta backup exits cleanly with verified completion (`Backup Successful.`).
   - Protocol handshake errors such as `ErrorCode 208` (device locked) never trigger confirmation; instead `iosbackup` applies a 6-hour per-device cooldown, calls `POST /v1/auth/aborted`, and alerts the operator.

## 2. Transport & Network Policy

- **Default transport**: LAN HTTPS with a device-generated ECDSA P-256 self-signed certificate pinned via leaf SPKI SHA-256 (`tls_mode: "pinned_spki"`, `spki_sha256: "sha256:<StdBase64>"`). System-CA HTTPS (`tls_mode: "system_ca"`) is also supported.
- **Plain HTTP opt-in**: Rejected by default. Allowed only when explicitly enabled per device (`allow_insecure_http: true`, `tls_mode: "none"`) and restricted to private LAN IPs inside the configured CIDR allowlist.
- **SSRF / DNS Rebinding Guard**:
  - Link-local `.local` mDNS hostnames, loopback (`127.0.0.0/8`, `::1`), link-local (`169.254.0.0/16`, `fe80::/10`), multicast, and HTTP `3xx` redirects are strictly blocked.
  - Private IP access is governed by `IOSBK_AUTOAUTH_ALLOW_CIDRS` (falls back to `IOSBK_WEBHOOK_ALLOW_CIDRS` if unset).
  - Multi-IP DNS results fail closed if any address violates policy; the client dials the validated IP literal directly.
  - Response bodies are capped at 8 KiB.

## 3. Authentication & Replay Protection

All requests include:

| Header | Description |
|---|---|
| `X-IOSBK-Protocol-Version` | Always `1` |
| `webhook-id` | Unique message ID (`msg_<32-hex>`) |
| `webhook-timestamp` | Unix timestamp in seconds (integer string) |
| `webhook-signature` | Standard Webhooks v1.0.0 signature: `v1,<StdBase64(HMAC-SHA256(key, id + "." + ts + "." + raw_body))>` (space-separated when rotating dual keys) |
| `X-IOSBK-Auth-Share` | **ONLY on `POST /v1/auth/unlock`**: `v1,<StdBase64(Share_B)>` |

Two replay protection modes are supported:

- **`challenge` (default, NTP-free)**: Before `POST /v1/auth/unlock`, `POST /v1/auth/confirmed`, and `POST /v1/auth/aborted`, the server calls `POST /v1/auth/challenge` and echoes the single-use 16-byte Base64 nonce in the JSON body `challenge` field (15 s TTL, consumed atomically on first use). Works reliably on air-gapped VLANs without NTP or RTC.
- **`timestamp`**: Receiver enforces `|now - webhook-timestamp| <= 30s` and caches `webhook-id` for 60 s.

## 4. HTTP Endpoints

### `GET /v1/status` (Read-Only Probe)

Never sends `X-IOSBK-Auth-Share` and must never trigger HID keystrokes.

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

Request: `{"device_id_hash":"sha256:..."}`  
Response (`200 OK`): `{"challenge":"<StdBase64 16B>","expires_in_sec":15}`

### `POST /v1/auth/unlock`

Single attempt (`max_attempts = 1`); the client retries **only once** on HTTP `401` with `error_code == "challenge_expired"`.

Request headers include `X-IOSBK-Auth-Share: v1,<StdBase64(Share_B)>`.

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

Responses:
- `200 OK`: `{"status":"accepted","job_id":"...","keystrokes_sent":true,"fuse_count":1,"fuse_max":2,"confirm_window_sec":30}`
- `423 Locked`: `{"error_code":"fuse_locked","fuse_count":2,"fuse_max":2,"fuse_locked":true}`
- `429 Too Many Requests`: optional `Retry-After` seconds header
- `502 Bad Gateway`: `{"error_code":"ble_not_ready"}` (must NOT increment `fuse_count` if no keystroke was emitted)

### `POST /v1/auth/confirmed`

Resets `fuse_count = 0` for the matching `device_id_hash` (only when not permanently locked).

```json
{
  "event": "auth.confirmed",
  "protocol_version": 1,
  "challenge": "...",
  "job_id": "job-20261226-01",
  "device_id_hash": "sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72",
  "trigger": "transfer_started"
}
```

`trigger` is `"transfer_started"` or `"backup_completed"`.

### `POST /v1/auth/aborted`

Notifies the receiver that an unconfirmed unlock failed; receiver returns current fuse state without resetting `fuse_count`.

```json
{
  "event": "auth.aborted",
  "protocol_version": 1,
  "challenge": "...",
  "job_id": "job-20261226-01",
  "device_id_hash": "sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72",
  "reason": "device_locked"
}
```

## 5. Split-Knowledge Cryptography & Test Vector #1

- **Device identifier**: `device_id_hash = "sha256:" + lowercase_hex(SHA-256(UTF8(UDID)))`
- **Key derivation**: `DEK = HKDF-SHA256(ikm = Share_A || Share_B, salt = 32B_salt, info = "iosbackup-autoauth-v1:dek:" + device_id_hash + ":" + key_id, length = 32)`
- **Fixed-length plaintext block (64 B)**: `[1B passcode_len (4..63)] || UTF8(passcode) || [zero padding to 64 B]`
- **AEAD**: `AES-256-GCM(key = DEK, nonce = 12B_nonce, plaintext = 64B_block, aad = "iosbackup-autoauth-v1|aad|" + device_id_hash + "|" + passcode_mode + "|" + key_id)`

### Bit-Exact Test Vector #1

| Field | Value |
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

## 6. Pairing Bundle Schema (Desensitized)

Paste the following pairing bundle JSON directly in **Settings -> Unlock Companion** (replace `192.168.1.42` with your companion's LAN IP):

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

When calling `POST /api/auto-auth/devices/{udid}/import` directly over HTTP, wrap the pairing bundle with explicit risk acknowledgement:

```json
{
  "bundle": { "...": "pairing bundle above" },
  "risk_acknowledged": true
}
```

Forbidden keys (`passcode`, `pin`, `password`, `share_a`, `ct`, `ciphertext`, `tag`, `nonce`, `salt`, `wifi_pass`, `ble_passkey`, `private_key`) are rejected at every nesting level.
