// assistant 实现远程 USB 配对助手：短码兑换、wss 隧道与 muxer 转发。
// 与 main.go 同包（package main），不依赖任何 internal 包——仓库架构约束
// 要求 cmd/* 只能依赖 internal/app，助手实现因此自包含在命令包内。
package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"
)

// 帧协议常量（与 NAS 侧 internal/app/assistant.go 保持一致）。
const (
	frameMagic    = 0xA7
	frameClaim    = 0x01
	frameMuxData  = 0x02
	frameMuxOpen  = 0x03
	frameMuxClose = 0x04
	framePing     = 0x05
	framePong     = 0x06

	frameMaxPayload = 4 << 20

	claimTimeout  = 15 * time.Second
	exchangePath  = "/api/assistant/exchange"
	wsPath        = "/assistant/ws"
	dialTimeout   = 10 * time.Second
	handshakeHTTP = "HTTP/1.1 101"
)

// InstallOptions install 子命令参数。
type InstallOptions struct {
	Server   string // NAS base URL
	Code     string // 6 位短码
	Muxer    string // 本机 muxer 地址；空则自动探测
	Insecure bool   // 跳过 TLS 校验（自签名部署）
}

type exchangeResponse struct {
	SessionID string `json:"session_id"`
	Token     string `json:"token"`
}

// RunInstall 完整 install 流程：兑换 token → 连接隧道 → 转发直到关闭。
func runInstall(opts InstallOptions) error {
	base := strings.TrimRight(opts.Server, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid --server %q", opts.Server)
	}

	// 1. 短码换 token。
	token, err := exchangeCode(u, opts.Code, opts.Insecure)
	if err != nil {
		return fmt.Errorf("exchange pairing code: %w", err)
	}
	fmt.Println("pairing code accepted; connecting tunnel ...")

	// 2. 解析本机 muxer。
	muxerAddr, err := resolveMuxer(opts.Muxer)
	if err != nil {
		return err
	}
	fmt.Printf("using local muxer %s\n", muxerAddr)

	// 3. 建立隧道并转发。
	wsURL := wsEndpointURL(u, token)
	if err := runTunnel(wsURL, muxerAddr, u.Scheme == "https" && opts.Insecure); err != nil {
		return err
	}
	fmt.Println("tunnel closed")
	return nil
}

// exchangeCode POST /api/assistant/exchange {"code": ...} → {"token": ...}。
func exchangeCode(base *url.URL, code string, insecure bool) (string, error) {
	client := &http.Client{Timeout: dialTimeout}
	if insecure && base.Scheme == "https" {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 用户显式 --insecure
		client.Transport = tr
	}
	body := strings.NewReader(`{"code":` + mustJSON(code) + `}`)
	endpoint := base.String() + exchangePath
	resp, err := client.Post(endpoint, "application/json", body)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var payload exchangeResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", fmt.Errorf("HTTP %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || payload.Token == "" {
		return "", fmt.Errorf("HTTP %d: pairing code rejected (expired, used, or invalid)", resp.StatusCode)
	}
	return payload.Token, nil
}

func mustJSON(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(raw)
}

// resolveMuxer 解析本机 muxer 地址：
//   - Windows：AMDS TCP 127.0.0.1:27015（Apple Devices 服务；缺失时提示安装）
//   - macOS/Linux：系统 usbmuxd unix socket /var/run/usbmuxd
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
		conn.Close()
		return amds, nil
	}
	const socket = "unix:///var/run/usbmuxd"
	// macOS 上系统 usbmuxd 实际监听 /var/run/usbmuxd；
	// Linux usbmuxd 同路径。缺失时提示安装 usbmuxd。
	if _, err := dialMuxer(socket); err != nil {
		return "", fmt.Errorf("usbmuxd socket not found at /var/run/usbmuxd; install usbmuxd (macOS: ships with macOS; Linux: sudo apt install usbmuxd) and keep the device connected")
	}
	return socket, nil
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

// wsEndpointURL 由 base URL 推出 wss/ws 隧道地址。
func wsEndpointURL(base *url.URL, token string) string {
	scheme := "wss"
	if base.Scheme == "http" {
		scheme = "ws"
	}
	ws := url.URL{Scheme: scheme, Host: base.Host, Path: wsPath, RawQuery: "token=" + url.QueryEscape(token)}
	return ws.String()
}

// runTunnel 连接 WS 并转发直到任一侧关闭。
func runTunnel(wsURL, muxerAddr string, skipVerify bool) error {
	conn, err := wsDial(wsURL, skipVerify)
	if err != nil {
		return fmt.Errorf("tunnel connect: %w", err)
	}
	defer conn.Close()

	tunnel := newTunnelConn(conn)
	session := extractSessionFromToken(wsURL)

	// CLAIM。
	if err := tunnel.writeAppFrame(frameClaim, []byte(`{"session_id":`+mustJSON(session)+`}`)); err != nil {
		return fmt.Errorf("send claim: %w", err)
	}
	deadline := time.Now().Add(claimTimeout)
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("claim timeout")
		}
		t, _, err := tunnel.readAppFrame()
		if err != nil {
			return fmt.Errorf("await claim ack: %w", err)
		}
		if t == framePong {
			break
		}
	}
	fmt.Println("tunnel established; waiting for pairing requests ...")

	// 转发循环。
	return tunnel.pump(muxerAddr)
}

func extractSessionFromToken(wsURL string) string {
	u, err := url.Parse(wsURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("token")
}
