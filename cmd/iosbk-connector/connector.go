package main

import (
	"crypto/tls"
	"encoding/json"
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
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit --insecure flag
		client.Transport = tr
	}
	body := strings.NewReader(`{"code":` + mustJSON(code) + `}`)
	endpoint := base.String() + exchangePath
	resp, err := client.Post(endpoint, "application/json", body)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var payload exchangeResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", "", fmt.Errorf("HTTP %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || payload.Token == "" || payload.SessionID == "" {
		return "", "", fmt.Errorf("HTTP %d: pairing code rejected (expired, used, or invalid)", resp.StatusCode)
	}
	return payload.SessionID, payload.Token, nil
}

func mustJSON(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(raw)
}

var defaultUnixMuxerAddr = "unix:///var/run/usbmuxd"

func resolveMuxer(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if runtime.GOOS == "windows" {
		const amds = "tcp://127.0.0.1:27015"
		conn, err := net.DialTimeout("tcp", "127.0.0.1:27015", 2*time.Second)
		if err != nil {
			return "", fmt.Errorf("Apple Mobile Device Service (AMDS) not reachable on 127.0.0.1:27015; install \"Apple Devices\" from the Microsoft Store or run: winget install Apple.AppleDevices")
		}
		_ = conn.Close()
		return amds, nil
	}
	conn, err := dialMuxer(defaultUnixMuxerAddr)
	if err != nil {
		return "", fmt.Errorf("usbmuxd socket not found at /var/run/usbmuxd; install usbmuxd (macOS: ships with macOS; Linux: sudo apt install usbmuxd) and keep the device connected")
	}
	_ = conn.Close()
	return defaultUnixMuxerAddr, nil
}

func dialMuxer(addr string) (net.Conn, error) {
	network, address := parseAddr(addr)
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(defaultCtx(), network, address)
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
