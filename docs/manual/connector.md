# Use the remote USB connector

[简体中文](connector.zh-CN.md) · [Back to the operations manual](../OPERATIONS.md)

Use the remote USB connector when your NAS or container host has no usable USB port or cannot reach your iPhone or iPad directly. Plug the device into any Windows, macOS, or Linux computer on the same network and run `iosbk-connector` to bridge that computer's USB muxer to the NAS over a WebSocket tunnel. The NAS runs pairing (`idevicepair`) and can also perform the first full USB backup over the tunnel, then enable Wi-Fi sync so later backups run wirelessly after you unplug the cable.

> [!NOTE]
> The remote USB connector is enabled by default (`IOSBK_CONNECTOR_ENABLED=true`) and has been verified on real devices across Linux, macOS, and Windows (x64). Set `IOSBK_CONNECTOR_ENABLED=false` to disable it.

## How it works

```text
+------------------+  WSS tunnel  +------------------------------+
| Desktop PC       |<------------>| NAS container                |
| iosbk-connector  |   MUX_DATA   |  remote-mux-bridge           |
| local muxer      |              |   /var/run/usbmuxd-remote    |
+------------------+              |  idevicepair / idevicebackup2|
        | USB                     +------------------------------+
        v                                       | /var/lib/lockdown
  iPhone / iPad                                 v
                                        pairing records (0600)
```

1. `iosbk-connector` bridges your computer's local muxer (Windows AMDS `tcp://127.0.0.1:27015` or macOS/Linux `/var/run/usbmuxd`) to the NAS over a WebSocket tunnel.
2. Inside the container, `remote-mux-bridge` listens on `/var/run/usbmuxd-remote`. Container commands (`idevice_id`, `idevicepair`, `ideviceinfo`, `idevicebackup2`, and `idevice_wifi_sync`) talk to that socket through `USBMUXD_SOCKET_ADDRESS`, just as if the device were plugged into the NAS.
3. The authenticated Web UI generates a one-time 8-character pairing code (31-character alphabet, 10-minute lifetime, single-use). `iosbk-connector` exchanges the code for a single-use 256-bit random session token and authenticates the tunnel with an `Authorization: Bearer` header.
4. After pairing succeeds, the container runs `idevice_wifi_sync on` to enable `EnableWifiConnections` on the device and requests the device's pairing record (`<UDID>.plist`) from the computer if the NAS does not already have one.

## Configuration (optional)

The connector is enabled by default (including Docker Compose and Synology `.spk` installations), so **Add remote device** is immediately available in the top-bar menu and empty-state onboarding card. You only need to add environment variables when disabling it or overriding the download mirror:

```yaml
environment:
  # Optional: set to "false" to hide UI triggers and return 403 on all connector endpoints.
  # IOSBK_CONNECTOR_ENABLED: "false"
  # Optional: override the download directory for air-gapped or slow GitHub networks.
  # IOSBK_CONNECTOR_DOWNLOAD_BASE_URL: "https://mirror.example.com/iosbk-connector"
```

After changing environment variables in Compose, recreate the container to apply them.

## Pair and back up a device

![Add remote device (Remote USB connector) dialog showing an active connector and platform selector](images/21-iosbk-connector-en.png)

1. **In the Web UI**, open **Add remote device** and select the computer's operating system (Windows, macOS, or Linux). The page creates a session and displays a one-line install and connect command.
2. **On the computer**, unlock the iPhone or iPad, plug it in with a data-capable USB cable, and run the command shown on the page:
   - Windows — open **PowerShell** (5.1 or newer; do not run this in Command Prompt `cmd.exe`):
     ```powershell
     powershell -ExecutionPolicy Bypass -Command "& ([scriptblock]::Create((iwr 'http://<NAS>:9000/static/connector/install.ps1' -UseBasicParsing))) -Server 'http://<NAS>:9000' -Code '<CODE>' -Version 'vX.Y.Z'"
     ```
   - macOS or Linux — open **Terminal**:
     ```bash
     curl -fsSL 'http://<NAS>:9000/static/connector/install.sh' | sh -s -- --server 'http://<NAS>:9000' --code '<CODE>' --version 'vX.Y.Z'
     ```
   The installer downloads `iosbk-connector` and `iosbk-connector-sha256sums.txt` from the matching GitHub Release tag (falling back to `releases/latest/download` for non-release builds, or using `IOSBK_CONNECTOR_DOWNLOAD_BASE_URL` when configured), verifies the SHA-256 checksum, reuses an already-installed matching version when present, and runs `iosbk-connector connect`.
3. **On the iPhone or iPad**, tap **Trust** and enter the device passcode when prompted.
4. **In the Web UI**, wait until the dialog reports **Pairing complete**. Keep the USB cable connected to finish the first full USB backup (allowing Wi-Fi sync setup and pairing-record transfer to complete), then unplug and continue with [Wi-Fi backups](wifi.md).

## Manage the connected connector

Open **Add remote device** at any time to check the **Connected connectors** panel at the top of the dialog. It lists the currently connected computer (hostname or platform, client IP, connection time, and bridged USB devices). Only one active connector tunnel is supported at a time; click **Disconnect** (or stop `iosbk-connector` in the terminal with `Ctrl+C`) before connecting a different computer.

## Requirements and limits

- The computer running `iosbk-connector` must reach the NAS Web UI port (default `9000` in Compose). If you place a reverse proxy with forward-auth or SSO (such as Authelia, Authentik, or Cloudflare Access) in front of the Web UI, bypass forward-auth for `/static/connector/install.sh`, `/static/connector/install.ps1`, `/api/connector/exchange`, and `/connector/ws` (and forward WebSocket `Upgrade` and `Authorization` headers), or connect over the LAN address directly.
- Windows requires the Apple Mobile Device Service (AMDS) listening on `127.0.0.1:27015`. Install **Apple Devices** from the Microsoft Store (`winget install 9NP83LWLPZ9K --source msstore` or `https://apps.microsoft.com/detail/9np83lwlpz9k`) or **iTunes for Windows** (`https://www.apple.com/itunes/download/win64`), and open it once so AMDS is running.
- macOS ships with `usbmuxd`. Linux requires `usbmuxd` installed and running (for example `sudo apt install usbmuxd && sudo systemctl enable --now usbmuxd`).
- For self-signed HTTPS servers, pass `--insecure` (`-Insecure` on Windows) only on a trusted LAN.
- Only one active connector tunnel is allowed at a time. Up to 8 pending sessions can exist concurrently. Pairing codes expire after 10 minutes and cannot be reused. Open **Add remote device** to view the currently connected connector (hostname, OS, IP, bridged devices) and disconnect it before switching to another computer.
- Pairing record transfer queries the local `usbmuxd` / AMDS daemon via its `ReadPairRecord` RPC first, so regular user privileges are usually sufficient on macOS, Windows, and Linux without needing `sudo` or Full Disk Access. Only if the local muxer does not return the record does `iosbk-connector` fall back to reading the system lockdown directory (where macOS restricts `/var/db/lockdown` to root + Full Disk Access and prints the exact `sudo <path-to-iosbk-connector> connect` command when needed).
- If the computer cannot reach GitHub directly, host the release binaries and `iosbk-connector-sha256sums.txt` on an internal HTTP(S) server and set `IOSBK_CONNECTOR_DOWNLOAD_BASE_URL`, or download `iosbk-connector` manually from GitHub Releases and run `iosbk-connector connect --server <URL> --code <CODE>`.

## Security boundaries

- Pairing codes are shown only in the authenticated Web UI, stored only as SHA-256 hashes, and consumed on first exchange.
- Session tokens are cryptographically random 256-bit opaque secrets stored on the server only as SHA-256 hashes (compared in constant time), transmitted only in the `Authorization: Bearer` header, single-use, and invalidated when the tunnel is reserved, closes, or reaches a terminal state.
- The tunnel uses a framed binary protocol over WebSocket (`[magic 0xA7][type:1B][len:4B BE][payload]`, protocol version `1`) carrying only usbmux streams and control messages, with sliding read/write deadlines and RFC 6455 handshake validation.
- Pairing record installation on the NAS rejects `SystemConfiguration`, accepts only UDIDs explicitly requested during the current session, validates size and XML/binary `bplist00` plist structure, writes atomically with `0600` permissions, and never overwrites an existing local pairing record.

## Packaging and distribution

- `cmd/iosbk-connector` is a self-contained Go binary using only the standard library.
- The main Docker image does not embed desktop connector binaries. Release builds publish five static binaries (`windows/amd64`, `darwin/amd64`, `darwin/arm64`, `linux/amd64`, `linux/arm64`) and `iosbk-connector-sha256sums.txt` to GitHub Releases.
- `tools/idevice_wifi_sync.c` is compiled inside the container image to toggle `EnableWifiConnections` on the paired device.
