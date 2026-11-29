# Trigger a backup from iPhone Shortcuts

[简体中文](shortcuts.zh-CN.md) · [Back to the manual](../OPERATIONS.md)

A single URL can start a backup and report progress, so Shortcuts, Siri or the iPhone Action button can back the phone up without opening the console. The URL carries its own long random token; the phone never needs the administrator password and never keeps a session.

The entry point only starts a backup and reads status. Stopping, deleting, restoring, unpacking and configuration changes still require a signed-in session.

## Create the trigger URL

1. Sign in, open the menu in the top-right corner and choose **Shortcuts** (or open `/shortcuts`).
2. Click **Create trigger URL**. A URL of the form `http://<host>:9000/hooks/backup?token=<token>` appears with a copy button.
3. Treat it like a password: anyone who has the URL can start a backup.

The token is stored in the encrypted secret store (`secrets.enc`), so it survives restarts and stays readable in the page. If the instance has no usable secret store, the page reports **Secret store unavailable** and the endpoint stays disabled (`404`).

## Build the shortcut

1. In Shortcuts, create a new shortcut and add the action **Get Contents of URL**.
2. Paste the trigger URL and keep the method on `GET`. No request body, no headers, no authentication.
3. Optionally add **Show Notification** and insert the response (`message`, or `device.name`) to see the result — useful when you run it from the lock screen.

The same shortcut works as a **Home Screen** button, a **Siri** phrase, the **Action button** (Shortcuts action), or an automation such as "When iPhone connects to Wi-Fi" or "When charger is connected".

## Request parameters

| Parameter | Meaning |
|---|---|
| `device` | Target device: full UDID, device name, or a UDID prefix of 4 or more characters. Optional when exactly one device is online. |
| `mode` | `auto` (default, incremental) or `full` (rebuild the whole local backup). |
| `format` | `format=text` returns a single plain-text line instead of JSON, handy for notifications. |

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
  "requested_mode": "auto"
}
```

| Status | `message_code` / `error_code` | Meaning |
|---|---|---|
| `404` | `api.hook_not_configured` | No trigger URL exists, or the secret store is unavailable |
| `401` | `api.hook_token_required` / `api.hook_token_invalid` | Missing or wrong token |
| `429` | `api.hook_rate_limited` | More than 10 invalid attempts from one address within a minute; wait and retry |
| `409` | `api.hook_device_offline` | No online device to pick; nothing specified with `device` |
| `409` | `api.hook_device_ambiguous` | Several devices are online; the response lists them, add `device=<udid>` |
| `409` | `api.hook_device_missing` | `device` matched no device |
| `409` | `error_code: offline` / `not_charging` / `low_battery` / `busy` | The same gate as the **Back up now** button, with `battery` and `min_battery` values |
| `409` | `api.backup_busy` | All backup slots are in use |

An existing charging or battery rule still applies: a shortcut cannot bypass "only when charging" or the minimum battery level. Change those rules per device in the console if the shortcut should always win.

## Check progress

`GET /hooks/status?token=<token>` returns the same state the console shows:

```json
{
  "ok": true,
  "backup_in_progress": 1,
  "devices": [
    {
      "udid": "00008140-…",
      "name": "iPhone",
      "online": true,
      "connection": "USB",
      "backing_up": true,
      "state": "running",
      "progress": {"state": "receiving", "phase": "receiving", "percent": 42.5}
    }
  ]
}
```

Add `&device=<udid>` to get a single `device` object instead of the list. Use it in a shortcut that starts a backup, waits, then reports the percentage or the last error.

## Command line

```sh
curl -s "http://<host>:9000/hooks/backup?token=<token>"
curl -s -H "Authorization: Bearer <token>" "http://<host>:9000/hooks/status"
```

## Rotate or disable

- **Regenerate** issues a new token immediately; the old URL stops working, so update the shortcut.
- **Disable** deletes the token; both `/hooks/*` routes answer `404` until a new URL is created.

Both actions use the normal session plus CSRF header, so a shortcut can never rotate its own credential.
