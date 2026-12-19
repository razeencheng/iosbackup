// Package buildinfo exposes metadata injected into release binaries at link time.
package buildinfo

// These development defaults can be overridden with go build -ldflags -X.
var (
	Version     = "v1.6.1"
	BuildDate   = "unknown"
	Commit      = "unknown"
	SourceURL   = "https://github.com/razeencheng/iosbackup"
	Description = "Crash-safe resumable history saving, dark mode, faster Wi-Fi backups, default-on Remote USB Connector, and clearer diagnostics"
)

const LicenseID = "AGPL-3.0-only"
