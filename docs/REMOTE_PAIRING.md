# Remote USB pairing assistant

When the NAS host has no usable USB port, or the device cannot be brought next to the NAS, plug the
iPhone/iPad into **any Windows, macOS, or Linux computer on the same network** and let the desktop
assistant expose that computer's USB muxer to the NAS over an encrypted tunnel. Pairing still happens
from the NAS side, and the pairing record is stored on the NAS in `/var/lib/lockdown`. After that the
cable can be removed and the NAS keeps using the device over Wi-Fi (including automatic backups).

## How it works

```
┌─────────────────┐  wss tunnel   ┌────────────────────────────┐
│ Assistant (PC)  │◄─────────────►│ NAS container              │
│ Windows/macOS/  │   MUX_DATA    │  remote-mux-bridge         │
│ Linux           │               │   pseudo usbmuxd socket    │
│ local muxer     │               │   /var/run/usbmuxd-remote  │
└─────────────────┘               │  idevicepair (runs on NAS) │
      │ USB                       └────────────────────────────┘
      ▼                                        │ /var/lib/lockdown
   iPhone / iPad                               ▼
                                          pairing records
```

- The assistant exposes the local muxer (AMDS `tcp://127.0.0.1:27015` on Windows, the system
  `usbmuxd` socket `/var/run/usbmuxd` on macOS/Linux) to the NAS through a wss reverse tunnel.
- Inside the container, `remote-mux-bridge` listens on a *pseudo* usbmuxd socket
  (`/var/run/usbmuxd-remote`). Container tools (`idevice_id`, `idevicepair`, `ideviceinfo`,
  `idevicebackup2`) reach the device through `USBMUXD_SOCKET_ADDRESS`, exactly as if it were
  plugged into the NAS.
- The tunnel is established with a one-time credential: the page creates a session and shows an
  8-character pairing code (32-symbol alphabet, ~40 bits of entropy, valid for 10 minutes and
  single-use). The assistant exchanges it for a session token and opens the tunnel.
- After pairing, the container calls `idevice_wifi_sync` to enable `EnableWifiConnections` on the
  device, and copies the device's pairing record from the computer to the NAS, so Wi-Fi keeps
  working after the cable is removed.

## Enable

The assistant is **on by default**; no configuration is required. To disable it (both `/assistant/ws`
and `/api/assistant/exchange` stop accepting traffic), set:

```yaml
environment:
  IOSBK_ASSISTANT_ENABLED: "false"
```

After the container starts, an **Add device** entry appears in the top-bar menu.

## Pairing steps

1. **NAS page**: open **Add device** and pick the computer's platform (Windows/macOS/Linux). The page
   creates a session, shows a one-line command, and displays the 8-character pairing code.
2. **Computer**: plug in the iPhone/iPad (unlocked), then run the command shown on the page.
   - Windows (PowerShell):
     ```powershell
     powershell -ExecutionPolicy Bypass -Command "& ([scriptblock]::Create((iwr 'http://<NAS>:9000/static/assistant/install.ps1' -UseBasicParsing))) -Server 'http://<NAS>:9000' -Code '<CODE>'"
     ```
   - macOS/Linux:
     ```bash
     curl -fsSL http://<NAS>:9000/static/assistant/install.sh | sh -s -- --server http://<NAS>:9000 --code <CODE>
     ```
   The script downloads the matching binary **from that NAS instance**, so the assistant version
   always matches the server that will pair the device.
3. When the device shows the trust prompt, tap **Trust** and enter the device passcode.
4. The page reports **Pairing completed** once the session is paired. You can unplug the cable; the
   NAS then reaches the device over Wi-Fi.

## Requirements and limits

- The computer must reach the NAS on port 9000 (or whatever `PORT` you configured).
- Windows needs Apple Devices (Microsoft Store) so the AMDS service listens on 27015. The assistant
  prints `winget install Apple.AppleDevices` when it is missing. A full iTunes installation is not
  required.
- macOS/Linux need the system `usbmuxd` (built in on macOS; `sudo apt install usbmuxd` on Linux).
- Self-signed or plain-HTTP deployments: point `--server` at `http://` or pass `--insecure`.
- One tunnel per session; at most 8 pending sessions; the pairing code expires after 10 minutes and
  is single-use.
- Wi-Fi discovery uses mDNS (`_apple-mobdev2._tcp`). If the device and the NAS are on different
  subnets, or the router blocks multicast, set the device IP in the device settings instead.
- iOS only maintains Wi-Fi sync reliably while the device is on power.

## Security notes

- The pairing code appears only on the authenticated page, is stored as a hash, and is never sent to
  the assistant in clear text after creation.
- The tunnel carries only usbmux byte streams plus control messages
  (`[magic 0xA7][type:1B][len:4B BE][payload]`, types `0x01`-`0x06`: CLAIM/MUX_DATA/MUX_OPEN/
  MUX_CLOSE/PING/PONG).
- Session tokens are HMAC-signed and expire with the session; closing the tunnel invalidates them.
- Pairing reuses the container's existing `idevicepair` path and never writes
  `SystemConfiguration.plist`.
- Pairing records are transferred over the tunnel only when the NAS does not already have one, and
  are written `0600`. Reading them follows a normal-user-first rule: `/var/lib/lockdown` on Linux and
  `%ProgramData%\Apple\Lockdown` on Windows are readable by the user running the assistant; macOS
  keeps them root-only, so the assistant prints the exact `sudo` command instead of failing silently.

## Build and packaging

- The assistant is a self-contained Go program (`cmd/iosbk-assistant`) using only the standard
  library.
- The image compiles all five targets (windows/amd64, darwin/amd64+arm64, linux/amd64+arm64) and
  serves them at `/assistant/download?os=<windows|darwin|linux>&arch=<amd64|arm64>`.
- `tools/idevice_wifi_sync.c` is compiled in the Dockerfile builder stage and collected by the
  dependency-analyzer stage.
