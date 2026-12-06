# Trigger a backup from iPhone Shortcuts

[简体中文](shortcuts.zh-CN.md) · [Back to the manual](../OPERATIONS.md)

A single URL can start a backup and report progress, so Shortcuts, Siri or the iPhone Action button can back the phone up without opening the console. The URL carries its own long random token; the phone never needs the administrator password and never keeps a session.

The entry point only starts a backup and reads status. Stopping, deleting, restoring, unpacking and configuration changes still require a signed-in session.

## Create the trigger URL

1. Sign in, open the menu in the top-right corner and choose **Shortcuts** (or open `/shortcuts`).
2. Click **Create trigger URL**. The page lists one URL per phone, e.g. `http://<host>:9000/hooks/backup/<udid>?token=<token>`, each with a copy button and a QR code.
3. Treat those URLs like passwords: anyone who has one can start a backup.

The token is stored in the encrypted secret store (`secrets.enc`), so it survives restarts and stays readable in the page. If the instance has no usable secret store, the page reports **Secret store unavailable** and the endpoint stays disabled (`404`).

## The URL already names the phone

The device lives in the path (`/hooks/backup/<udid>`), so **no `device` parameter is needed** — the shortcut holds one fixed URL:

```
http://<host>:9000/hooks/backup/00008140-000424382680801C?token=<token>
http://<host>:9000/hooks/status/00008140-000424382680801C?token=<token>
```

- The page renders one block per phone: URL on the left, QR code on the right. Scanning it with the camera triggers a backup (Safari opens the URL).
- Switching phones means switching URLs, so a shortcut can never back up the wrong device.
- If exactly one device is online you can still keep a single generic `/hooks/backup?token=<token>` URL; see the parameter table below.

## Build the shortcut

1. In Shortcuts, create a new shortcut and add the action **Get Contents of URL**.
2. Paste that phone's URL and keep the method on `GET`. No request body, no headers, no authentication.
3. Optionally add **Show Notification** and insert the response (`message`, or `device.name`) to see the result — useful when you run it from the lock screen.

The same shortcut works as a **Home Screen** button, a **Siri** phrase, the **Action button** (Shortcuts action), or an automation such as "When iPhone connects to Wi-Fi" or "When charger is connected".

## Request parameters

| Parameter | Meaning |
|---|---|
| `device` | Optional. Target device: full UDID, device name, or a UDID prefix of 4 or more characters. Not needed when the URL already ends with `/hooks/backup/<udid>`; only for a shared generic URL. |
| `mode` | `auto` (default, incremental) or `full` (rebuild the whole local backup). |
| `format` | `format=text` returns a single plain-text line instead of JSON, handy for notifications. |

Device names in the path are URL-encoded, so names containing spaces or slashes work too.

The token is accepted in three places, in this order: `Authorization: Bearer <token>`, the `X-IOSBK-Hook-Token` header, and the `token` query parameter. Use the header form when a reverse proxy or CDN records query strings in its access log.

## Responses

A successful trigger returns `202`:

```json
{
  "ok": true,
  "state": "started",
  "message": "Backup started.",
  "device": {"udid": "00008140-…", "name": "iPhone", "online": true, "connection": "USB"},
  "backup_job_id": "bkp-…",
  "requested_mode": "auto",
  "status_url": "http://<host>:9000/hooks/status/00008140-…?token=<token>"
}
```

`status_url` already points at the same phone, so a shortcut can chain straight into a progress check.

| Status | `message_code` / `error_code` | Meaning |
|---|---|---|
| `404` | `api.hook_not_configured` | No trigger URL exists, or the secret store is unavailable |
| `401` | `api.hook_token_required` / `api.hook_token_invalid` | Missing or wrong token |
| `429` | `api.hook_rate_limited` | More than 10 invalid attempts from one address within a minute; wait and retry |
| `409` | `api.hook_device_offline` | No online device to pick; nothing specified |
| `409` | `api.hook_device_ambiguous` | Several devices are online; the response lists them, use the per-device URL |
| `409` | `api.hook_device_missing` | The path segment or `device` matched no device |
| `409` | `error_code: offline` / `not_charging` / `low_battery` / `busy` | The same gate as the **Back up now** button, with `battery` and `min_battery` values |
| `409` | `api.backup_busy` | All backup slots are in use |

An existing charging or battery rule still applies: a shortcut cannot bypass "only when charging" or the minimum battery level. Change those rules per device in the console if the shortcut should always win.

## Check progress

`GET /hooks/status/<udid>?token=<token>` returns just that device:

```json
{
  "ok": true,
  "backup_in_progress": 1,
  "device": {
    "udid": "00008140-…",
    "name": "iPhone",
    "online": true,
    "connection": "USB",
    "backing_up": true,
    "state": "running",
    "progress": {"state": "receiving", "phase": "receiving", "percent": 42.5}
  }
}
```

Drop the device from the path (`/hooks/status?token=<token>`) to get every device instead — handy for a shortcut that reports the whole fleet.

## Command line

```sh
curl -s "http://<host>:9000/hooks/backup/<udid>?token=<token>"
curl -s -H "Authorization: Bearer <token>" "http://<host>:9000/hooks/status/<udid>"
```

## Rotate or disable

- **Regenerate** issues a new token immediately; every old URL (and QR code) stops working, so update the shortcuts.
- **Disable** deletes the token; both `/hooks/*` routes answer `404` until a new URL is created.

Both actions use the normal session plus CSRF header, so a shortcut can never rotate its own credential.
