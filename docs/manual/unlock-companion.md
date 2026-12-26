# Configure Unlock Companion for overnight backups

[简体中文](unlock-companion.zh-CN.md) · [Protocol Spec](../AUTO_AUTH_PROTOCOL.md) · [Operations Manual](../OPERATIONS.md)

iOS 16.1+ prompts for your iPhone lockscreen passcode when starting a scheduled backup. **Unlock Companion** pairs a local Bluetooth keyboard device (such as an ESP32-C3/S3 running the reference companion firmware, or any third-party receiver implementing the [open Auto-Auth Webhook v1 protocol](../AUTO_AUTH_PROTOCOL.md)) so unattended overnight backups can complete without storing your passcode on the `iosbackup` server.

> **Important safety notice (please read before enabling)**  
> A Bluetooth keyboard cannot detect which foreground app is currently open on an unlocked phone. **Always schedule automatic backups during overnight sleep and charging hours** (for example `02:00–05:00`) and keep the default **Scheduled automatic backups only** setting enabled so keystrokes are never typed into an active chat box or input field.

## Prerequisites

1. The iPhone already completes a [Wi-Fi backup](wifi.md) with `iosbackup`.
2. `iosbackup` has an active secret store (`secret_key` / `secrets.enc`).
3. On your iPhone, verify **Settings -> Accessibility -> Keyboards -> Full Keyboard Access** is turned **OFF** (when enabled, iOS intercepts spacebar/navigation keys differently on the lock screen).
4. Set `IOSBK_AUTOAUTH_ALLOW_CIDRS` in Compose to allow outbound LAN connections to your companion's private IP (for example `IOSBK_AUTOAUTH_ALLOW_CIDRS=192.168.1.42/32`, replacing with your companion's actual LAN IP). If unset, `iosbackup` inherits `IOSBK_WEBHOOK_ALLOW_CIDRS`.

## 3-step setup

1. Open **Settings (gear menu) -> Unlock Companion** (`/auto-auth`) and click **Copy Device ID** next to the target iPhone.
2. In the **How to set up** card on that page, click **Flash & Setup Tool** to flash the companion firmware over USB Web Serial in Chrome/Edge, enter your lockscreen passcode locally in the browser (split-encrypted before writing to the board), and pair Bluetooth with your iPhone using a 6-digit passkey.
3. Copy the desensitized pairing config generated at the end, return to `/auto-auth`, click **Add Companion**, paste the JSON, confirm the safety checklist, and save. Click **Test Connection** to verify pinned HTTPS and BLE status (this read-only probe never types keys).

## 2-attempt hardware fuse & recovery

To protect your iPhone from iOS's 10-failed-passcode erase limit:

- Before typing any key, the companion increments a non-volatile counter.
- `iosbackup` sends a confirmation callback to reset the counter to `0` **only** when backup data transfer starts (or a zero-delta backup completes cleanly).
- If an unlock is not confirmed, `iosbackup` pauses automatic dispatch for **6 hours** and sends an alert.
- After **2 consecutive unconfirmed attempts**, the companion permanently latches (`Fuse locked`, HTTP `423`).

To recover after a fuse lock:
1. Check whether your iPhone lockscreen passcode changed or a "Trust This Computer" prompt is waiting.
2. Hold the physical **BOOT** button on the companion board for 3 seconds (or re-provision if your passcode changed).
3. Return to **Settings -> Unlock Companion** and click **Check Again** to confirm `0/2`.

## Removing a companion

Open **Settings** for the device in `/auto-auth` and click **Remove Binding**. `iosbackup` deletes its server key shares (`Share_B` and `K_hmac`) from `secrets.enc` before removing the device entry. Also forget the Bluetooth companion in iPhone **Settings -> Bluetooth**.
