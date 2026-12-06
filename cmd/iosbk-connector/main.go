// iosbk-connector bridges a desktop USB muxer (Windows AMDS or macOS/Linux
// usbmuxd) to an iOS Backup server over a one-time-authenticated WebSocket
// tunnel. Kept self-contained in package main to satisfy cmd/* dependency rules.
package main

import (
	"flag"
	"fmt"
	"os"
)

// Overridden at release build time with -ldflags "-X main.version=vX.Y.Z".
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "connect":
		fs := flag.NewFlagSet("connect", flag.ExitOnError)
		server := fs.String("server", "", "NAS base URL, e.g. https://nas:9000")
		code := fs.String("code", "", "pairing code shown on the NAS page (8 chars, case-sensitive)")
		muxer := fs.String("muxer", "", `local muxer address (default: auto-detect: tcp://127.0.0.1:27015 on Windows, unix:///var/run/usbmuxd otherwise)`)
		insecure := fs.Bool("insecure", false, "skip TLS certificate verification (self-signed deployments)")
		_ = fs.Parse(os.Args[2:])
		if *server == "" || *code == "" {
			fmt.Fprintln(os.Stderr, "error: --server and --code are required")
			usage()
			os.Exit(2)
		}
		if err := runConnect(ConnectOptions{
			Server:   *server,
			Code:     *code,
			Muxer:    *muxer,
			Insecure: *insecure,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "version", "--version", "-v":
		fmt.Println("iosbk-connector", version)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `iosbk-connector - remote USB connector for iOS Backup

Usage:
  iosbk-connector connect --server <URL> --code <CODE> [--muxer <addr>] [--insecure]
  iosbk-connector version

Examples:
  iosbk-connector connect --server https://nas.local:9000 --code ABCD2345
`)
}
