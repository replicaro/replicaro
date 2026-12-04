module github.com/local/replicaro

go 1.27.4

// Go 1.27 changed this default so that SSL_CERT_FILE and SSL_CERT_DIR replace
// the system's own certificate verification on Windows and macOS. Replicaro's
// HTTPS requests (update check, webhooks) keep using the system verifier, as
// the bundled Restic and rclone builds do, so one computer can't trust a
// server for one part of the app and refuse it for another.
godebug x509sslcertoverrideplatform=0

require (
	github.com/godbus/dbus/v5 v5.2.2
	github.com/google/uuid v1.6.0
	github.com/robfig/cron/v3 v3.0.1
	golang.org/x/sys v0.44.0
	golang.org/x/text v0.39.0
	modernc.org/sqlite v1.53.0
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	modernc.org/libc v1.73.4 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)
