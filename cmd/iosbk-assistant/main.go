// iosbk-assistant：三平台（Windows/macOS/Linux）远程 USB 配对助手。
//
// 把本机 muxer（Windows AMDS TCP 127.0.0.1:27015 / macOS、Linux 系统 usbmuxd
// unix socket /var/run/usbmuxd）通过 wss 反向隧道暴露给 NAS：
//
//	iosbk-assistant install --server https://nas:9000 --code 123456
//
// install 流程：
//  1. 用 6 位短码向 POST /api/assistant/exchange 换一次性 token（TTL 10 分钟，单次消费）
//  2. 连接 wss://<server>/assistant/ws?token=...，发送 CLAIM 帧认领会话
//  3. 转发循环：NAS 的 MUX_DATA(streamID) → 在 muxer 上开 TCP/unix 连接并搬运字节；
//     muxer 响应 → MUX_DATA 帧回传；连接结束 → MUX_CLOSE
//
// 帧协议与 NAS 侧一致：WS 二进制消息内 [magic 0xA7][type:1B][len:4B BE][payload]，
// payload 前缀 [streamID:4B BE]。配对由 NAS 视角执行（idevicepair 跑在容器内），
// 助手只做字节搬运，不读配对记录。
package main

import (
	"flag"
	"fmt"
	"os"

	"iosbackup/internal/assistant"
)

const version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "install":
		fs := flag.NewFlagSet("install", flag.ExitOnError)
		server := fs.String("server", "", "NAS base URL, e.g. https://nas:9000")
		code := fs.String("code", "", "6-digit pairing code shown on the NAS page")
		muxer := fs.String("muxer", "", `local muxer address (default: auto-detect: tcp://127.0.0.1:27015 on Windows, unix:///var/run/usbmuxd otherwise)`)
		insecure := fs.Bool("insecure", false, "skip TLS certificate verification (self-signed deployments)")
		fs.Parse(os.Args[2:])
		if *server == "" || *code == "" {
			fmt.Fprintln(os.Stderr, "error: --server and --code are required")
			usage()
			os.Exit(2)
		}
		if err := assistant.RunInstall(assistant.InstallOptions{
			Server:   *server,
			Code:     *code,
			Muxer:    *muxer,
			Insecure: *insecure,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "version", "--version", "-v":
		fmt.Println("iosbk-assistant", version)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `iosbk-assistant — remote USB pairing assistant for iOS Backup

Usage:
  iosbk-assistant install --server <URL> --code <NNNNNN> [--muxer <addr>] [--insecure]
  iosbk-assistant version

Examples:
  iosbk-assistant install --server https://nas.local:9000 --code 482913
`)
}
