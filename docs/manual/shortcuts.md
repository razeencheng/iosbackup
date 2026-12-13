# Trigger a backup from iPhone Shortcuts

[简体中文](shortcuts.zh-CN.md) · [Back to the manual](../OPERATIONS.md)

A tokenised URL lets Shortcuts, Siri or the iPhone Action button start a backup with `POST` and read progress with `GET` without opening the console, entering the administrator password or keeping a browser session.

## Scope and security boundary

- **Narrow actions:** The token can only **start a backup** (`POST /hooks/backup`) and **read backup status** (`GET /hooks/status`). Stopping, deleting, restoring, unpacking and configuration changes still require a signed-in administrator session.
- **Automatic-backup hold is preserved:** Shortcut backups are recorded with `source: "shortcut"` in task history and do **not** clear an administrator's paused automatic-backup hold.
- **Instance-wide token & SHA-1 device ID:** All per-device URLs on an instance share **one** token (`hook.backup_token.v1` in `secrets.enc`) and identify each phone by the lowercase SHA-1 digest of its UDID (`<device_id>`), so raw hardware UDIDs are never exposed in URLs, QR codes or `/hooks/*` responses. Anyone who obtains one phone's URL can read all device statuses and trigger any device on the same instance — treat every URL like a password.

## Create the trigger URL

1. Sign in, open the menu in the top-right corner and choose **Shortcuts** (or open `/shortcuts`).
2. Click **Create trigger URL**. The page lists one URL per phone, e.g. `http://<host>:9000/hooks/backup/<device_id>?token=<token>`, together with each device's SHA-1 ID, a copy button and an offline SVG QR code.
3. If you opened the console over a loopback address (`localhost` / `127.0.0.1`), replace the host with the server's LAN address before using it on an iPhone.

The token is stored in the encrypted secret store (`secrets.enc`), so it survives restarts and stays readable on the page. If the instance has no usable secret store, the page reports **Secret store unavailable** and the endpoint stays disabled (`404`).

## Per-device URLs and QR codes

The phone's SHA-1 device ID lives in the path (`/hooks/backup/<device_id>`), so **no `device` parameter is needed** and the raw hardware UDID stays private — each shortcut holds one fixed URL:

```
http://<host>:9000/hooks/backup/<device_id>?token=<token>
http://<host>:9000/hooks/status/<device_id>?token=<token>
```

- **Scanning the QR code with the iPhone camera** opens a lightweight confirmation page in Safari (`GET /hooks/backup/<device_id>?token=<token>`). Opening or refreshing the page never starts a backup on its own — tap **Start backup** to submit the `POST` request and check progress. This prevents link previews, prefetches or accidental scans from launching backups.
- Note that opening a query-token URL in Safari still visits that URL once in the browser; for routine automation, prefer a `POST` shortcut (ideally with an `Authorization: Bearer` header when behind a reverse proxy).
- If a URL exceeds the 213-byte offline QR code limit (for example with a very long hostname), the page omits the QR image and asks you to copy the URL instead.

## Build the shortcut

1. In Shortcuts, create a new shortcut and add the action **Get Contents of URL**.
2. Paste that phone's URL and change **Method** from `GET` to **`POST`**. No request body is needed.
3. Optionally pass the token in a header (`Authorization: Bearer <token>` or `X-IOSBK-Hook-Token: <token>`) and omit `?token=...` from the URL when a reverse proxy logs query strings.
4. Optionally add **Show Notification** and insert the response (`message` in JSON, or the plain-text line with `format=text`) to see the result from the lock screen.

The same shortcut works as a **Home Screen** button, a **Siri** phrase, the **Action button** (Shortcuts action), or an automation such as "When iPhone connects to Wi-Fi" or "When charger is connected".

## Request parameters

| Parameter | Meaning |
|---|---|
| `device` | Optional. Target device: full SHA-1 device ID, unique device name, or a unique SHA-1 prefix of 4 or more characters. Not needed when the URL already ends with `/hooks/backup/<device_id>` or `/hooks/status/<device_id>`; the path always takes precedence over `device=`. |
| `mode` | `auto` (default, automatic mode selection — incremental when a compatible baseline exists, otherwise full) or `full` (force a full local backup). |
| `format` | `format=text` returns a single plain-text line instead of JSON across trigger, status and error responses, handy for notifications. |

Device names in the path are URL-encoded, so names containing spaces or slashes work too. Duplicate device names or ambiguous SHA-1 prefixes are always rejected with `409` and a candidate list rather than picking one silently. Raw hardware UDIDs are not accepted or returned by `/hooks/*`.

The token is accepted in three places, in this order: `Authorization: Bearer <token>`, the `X-IOSBK-Hook-Token` header, and the `token` query parameter.

## Trigger responses (`POST /hooks/backup`)

A successful trigger returns `202`:

```json
{
  "ok": true,
  "state": "started",
  "source": "shortcut",
  "message": "Backup started.",
  "device": {"device_id": "<device_id>", "name": "iPhone", "online": true, "connection": "usb"},
  "backup_job_id": "bkp-…",
  "requested_mode": "auto",
  "status_url": "http://<host>:9000/hooks/status/<device_id>?token=<token>"
}
```

`status_url` points at the same phone. When the trigger request authenticated with a header (`Authorization: Bearer` or `X-IOSBK-Hook-Token`), `status_url` omits `?token=` so the credential is not placed back into query logs.

| Status | `message_code` / `error_code` | Meaning |
|---|---|---|
| `404` | `api.hook_not_configured` | No trigger URL exists, or the secret store is unavailable |
| `401` | `api.hook_token_required` / `api.hook_token_invalid` | Missing or wrong token |
| `405` | `api.hook_post_required` | Non-browser `GET` to `/hooks/backup` (switch the shortcut method to `POST`) |
| `429` | `api.hook_rate_limited` | More than 10 invalid attempts from one source address within a minute (includes `Retry-After`; requests carrying a valid token are not blocked by invalid attempts from a shared reverse proxy) |
| `400` | `api.invalid_backup_mode` | `mode` is neither `auto` nor `full` |
| `409` | `api.hook_device_offline` | No online device to pick when no device was specified |
| `409` | `api.hook_device_ambiguous` / `api.hook_device_query_ambiguous` | Several devices are online (omitted target) or several devices match the name/prefix; the response lists candidates |
| `409` | `api.hook_device_missing` | The path segment or `device` matched no device |
| `409` | `error_code: offline` / `not_charging` / `low_battery` / `busy` / `connection_unavailable` / `removed` / `removal_pending` | Same admission gates as **Back up now** (including active scheduled checks), with `battery` and `min_battery` values |
| `409` | `api.backup_busy` (`error_code: backup_busy`) | All backup concurrency slots are in use |

Existing charging and battery rules still apply: a shortcut cannot bypass "only when charging" or the minimum battery level.

## Check progress (`GET /hooks/status`)

`GET /hooks/status/<device_id>` returns that device (and counts `backup_in_progress` only for the returned device(s), using active backup jobs rather than unpack/check locks):

```json
{
  "ok": true,
  "backup_in_progress": 1,
  "message": "iPhone: backing up (42.5%).",
  "device": {
    "device_id": "<device_id>",
    "name": "iPhone",
    "online": true,
    "connection": "usb",
    "backing_up": true,
    "state": "running",
    "active_operation": "backup",
    "progress": {"state": "running", "phase": "receiving", "percent": 42.5}
  }
}
```

Drop the device from the path (`/hooks/status`) to get every device instead — handy for a shortcut that reports the whole fleet. Add `format=text` to receive the localized one-line `message` directly. Failure details use stable `last_backup_error_code` and `last_backup_message_code` fields rather than raw host diagnostics.

## Command line

```sh
curl -s -X POST -H "Authorization: Bearer <token>" "http://<host>:9000/hooks/backup/<device_id>"
curl -s -H "Authorization: Bearer <token>" "http://<host>:9000/hooks/status/<device_id>"
```

## Rotate or disable

- **Regenerate** issues a new token immediately; every old URL and QR code stops working, so update your shortcuts.
- **Disable** deletes the token; all `/hooks/*` routes answer `404` until a new URL is created.

Both actions require the normal administrator session and CSRF header, so a shortcut can never rotate its own credential.
