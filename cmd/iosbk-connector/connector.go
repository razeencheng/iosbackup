package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"
)

const (
	frameMagic      = 0xA7
	protocolVersion = 1
	frameClaim      = 0x01
	frameMuxData    = 0x02
	frameMuxOpen    = 0x03
	frameMuxClose   = 0x04
	framePing       = 0x05
	framePong       = 0x06

	frameMaxPayload uint64 = 4 << 20

	claimTimeout = 15 * time.Second
	exchangePath = "/api/connector/exchange"
	wsPath       = "/connector/ws"
	dialTimeout  = 10 * time.Second
)

var stderrWriter io.Writer = os.Stderr

type ConnectOptions struct {
	Server   string
	Code     string
	Muxer    string
	Insecure bool
}

type exchangeResponse struct {
	SessionID string `json:"session_id"`
	Token     string `json:"token"`
	Error     string `json:"error,omitempty"`
}

type claimPayload struct {
	SessionID       string `json:"session_id"`
	ProtocolVersion int    `json:"protocol_version"`
}

type claimAckPayload struct {
	OK              bool   `json:"ok"`
	ProtocolVersion int    `json:"protocol_version"`
	Error           string `json:"error,omitempty"`
}

func runConnect(opts ConnectOptions) error {
	base := strings.TrimRight(opts.Server, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid --server %q", opts.Server)
	}

	muxerAddr, err := resolveMuxer(opts.Muxer)
	if err != nil {
		return err
	}
	fmt.Printf("using local muxer %s\n", muxerAddr)

	sessionID, token, err := exchangeCode(u, opts.Code, opts.Insecure)
	if err != nil {
		return fmt.Errorf("exchange pairing code: %w", err)
	}
	fmt.Println("pairing code accepted; connecting tunnel ...")

	wsURL := wsEndpointURL(u)
	if err := runTunnel(wsURL, token, muxerAddr, sessionID, u.Scheme == "https" && opts.Insecure); err != nil {
		return err
	}
	fmt.Println("tunnel closed")
	return nil
}

func exchangeCode(base *url.URL, code string, insecure bool) (string, string, error) {
	client := &http.Client{Timeout: dialTimeout}
	if insecure && base.Scheme == "https" {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true,
		}
		client.Transport = tr
	}
	reqBody, err := json.Marshal(struct {
		Code string `json:"code"`
	}{Code: code})
	if err != nil {
		return "", "", err
	}
	endpoint := base.String() + exchangePath
	resp, err := client.Post(endpoint, "application/json", bytes.NewReader(reqBody))
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", fmt.Errorf("HTTP %d: read response: %w", resp.StatusCode, err)
	}
	trimmed := bytes.TrimSpace(raw)
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/html") || bytes.HasPrefix(trimmed, []byte("<")) {
		return "", "", fmt.Errorf(
			"HTTP %d: server returned HTML instead of JSON; a reverse proxy or SSO portal (such as Authelia) may be intercepting %s. Bypass forward-auth for /static/connector/*, %s, and %s, or use the server's LAN address directly",
			resp.StatusCode, exchangePath, exchangePath, wsPath,
		)
	}
	var payload exchangeResponse
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return "", "", fmt.Errorf("HTTP %d: unexpected non-JSON response from server: %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || payload.Token == "" || payload.SessionID == "" {
		return "", "", exchangeRejectedError(resp.StatusCode, payload.Error)
	}
	return payload.SessionID, payload.Token, nil
}

func exchangeRejectedError(status int, detail string) error {
	switch status {
	case http.StatusForbidden:
		return errors.New("HTTP 403: remote USB connector is disabled on the server; set IOSBK_CONNECTOR_ENABLED=true and restart the server")
	case http.StatusConflict:
		return errors.New("HTTP 409: pairing code was already used; generate a new pairing code on the server page")
	case http.StatusGone:
		return errors.New("HTTP 410: pairing code expired; generate a new pairing code on the server page")
	case http.StatusNotFound:
		return errors.New("HTTP 404: pairing code rejected (expired, used, or invalid); generate a new pairing code on the server page")
	default:
		if detail != "" {
			return fmt.Errorf("HTTP %d: pairing code rejected (%s)", status, detail)
		}
		return fmt.Errorf("HTTP %d: pairing code rejected (expired, used, or invalid)", status)
	}
}

var defaultUnixMuxerAddr = "unix:///var/run/usbmuxd"

func muxerUnavailableError(goos string) error {
	switch goos {
	case "windows":
		return errors.New("Apple Mobile Device Service (AMDS) is not reachable on 127.0.0.1:27015.\n" +
			"  Install Apple Devices from the Microsoft Store (https://apps.microsoft.com/detail/9np83lwlpz9k or `winget install 9NP83LWLPZ9K --source msstore`)\n" +
			"  or iTunes for Windows (https://www.apple.com/itunes/download/win64), open it once, and verify the Apple Mobile Device Service is running.")
	case "darwin":
		return errors.New("usbmuxd socket not found at /var/run/usbmuxd.\n" +
			"  macOS includes usbmuxd by default; unlock the iPhone/iPad, reconnect a data-capable USB cable, and retry.")
	default:
		return errors.New("usbmuxd socket not found at /var/run/usbmuxd.\n" +
			"  Install and start usbmuxd first (Debian/Ubuntu: `sudo apt install usbmuxd && sudo systemctl enable --now usbmuxd`; Fedora: `sudo dnf install usbmuxd`; Arch: `sudo pacman -S usbmuxd`),\n" +
			"  then unlock and reconnect the iPhone/iPad with a data-capable USB cable.")
	}
}

func resolveMuxer(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if runtime.GOOS == "windows" {
		const amds = "tcp://127.0.0.1:27015"
		conn, err := net.DialTimeout("tcp", "127.0.0.1:27015", 2*time.Second)
		if err != nil {
			return "", muxerUnavailableError("windows")
		}
		_ = conn.Close()
		return amds, nil
	}
	conn, err := dialMuxer(defaultUnixMuxerAddr)
	if err != nil {
		return "", muxerUnavailableError(runtime.GOOS)
	}
	_ = conn.Close()
	return defaultUnixMuxerAddr, nil
}

func dialMuxer(addr string) (net.Conn, error) {
	network, address := parseAddr(addr)
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(context.Background(), network, address)
}

func parseAddr(addr string) (network, address string) {
	switch {
	case strings.HasPrefix(addr, "tcp://"):
		return "tcp", strings.TrimPrefix(addr, "tcp://")
	case strings.HasPrefix(addr, "unix://"):
		return "unix", strings.TrimPrefix(addr, "unix://")
	default:
		return "tcp", addr
	}
}

func wsEndpointURL(base *url.URL) string {
	scheme := "wss"
	if base.Scheme == "http" {
		scheme = "ws"
	}
	ws := url.URL{Scheme: scheme, Host: base.Host, Path: wsPath}
	return ws.String()
}

func runTunnel(wsURL, token, muxerAddr, sessionID string, skipVerify bool) error {
	conn, err := wsDial(wsURL, token, skipVerify)
	if err != nil {
		return fmt.Errorf("tunnel connect: %w", err)
	}
	defer conn.Close()

	tunnel := newTunnelConn(conn)

	claimBody, err := json.Marshal(claimPayload{
		SessionID:       sessionID,
		ProtocolVersion: protocolVersion,
	})
	if err != nil {
		return fmt.Errorf("encode claim: %w", err)
	}
	if err := tunnel.writeAppFrame(frameClaim, claimBody); err != nil {
		return fmt.Errorf("send claim: %w", err)
	}
	deadline := time.Now().Add(claimTimeout)
	_ = conn.SetReadDeadline(deadline)
	for {
		t, body, err := tunnel.readAppFrame()
		if err != nil {
			return fmt.Errorf("await claim ack: %w", err)
		}
		if t == framePong {
			var ack claimAckPayload
			if len(body) > 0 && json.Unmarshal(body, &ack) == nil && !ack.OK {
				if ack.Error != "" {
					return fmt.Errorf("server rejected claim: %s", ack.Error)
				}
				return fmt.Errorf("server rejected claim (protocol mismatch or invalid session)")
			}
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	fmt.Println("tunnel established; waiting for pairing requests ...")

	return tunnel.pump(muxerAddr)
}
