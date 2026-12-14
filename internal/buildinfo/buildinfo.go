// Package buildinfo exposes metadata injected into release binaries at link time.
package buildinfo

// These development defaults can be overridden with go build -ldflags -X.
var (
	Version     = "v1.6.0"
	BuildDate   = "unknown"
	Commit      = "unknown"
	SourceURL   = "https://github.com/razeencheng/iosbackup"
	Description = "Remote USB connector, Shortcuts triggers, trusted devices, unified UI, and backup reliability improvements"
)

const LicenseID = "AGPL-3.0-only"
