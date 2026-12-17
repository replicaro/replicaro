package api

import (
	"context"
	"database/sql"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/local/replicaro/database"
	"github.com/local/replicaro/runtimeendpoint"
)

const maxJSONBodyBytes int64 = 4 << 20

type securityContextKey struct{}

type requestSecurity struct {
	endpoint runtimeendpoint.Endpoint
	// lanOrigins are the HTTPS origins from --lan-origin, served by the user's
	// own reverse proxy. Nil (no flag) keeps the checks loopback-only. Two
	// constructors build a requestSecurity (the web UI handler and the API
	// handler, which re-wraps every /api/ request with its own copy), and both
	// must carry this list: with it on only one side the page loads but every
	// API call is rejected, or the other way round.
	lanOrigins runtimeendpoint.LANOrigins
	clientUUID string
}

func installationUUID(db *sql.DB) string {
	if db == nil {
		return ""
	}
	id, err := database.InstallationID(db)
	if err != nil {
		return ""
	}
	return id
}

var endpointMethods = map[string][]string{
	"/api/health": {http.MethodGet}, "/api/integrations": {http.MethodGet},
	"/api/vaults/connect/preview": {http.MethodPost}, "/api/vaults/connect": {http.MethodPost},
	"/api/vaults/connect/retry":   {http.MethodPost},
	rcloneRemoteListPath:          {http.MethodPost},
	"/api/filesystem/directories": {http.MethodGet}, "/api/dashboard": {http.MethodGet},
	"/api/dashboard/issues": {http.MethodGet}, "/api/dashboard/issues/review": {http.MethodPost},
	"/api/dashboard/timeline": {http.MethodGet}, "/api/dashboard/activity": {http.MethodGet},
	"/api/operations/active": {http.MethodGet}, "/api/operations/latest-by-vault": {http.MethodGet},
	"/api/operations/live": {http.MethodGet}, "/api/operations/cancel": {http.MethodPost},
	"/api/operations/output":       {http.MethodGet},
	"/api/operations/locked-files": {http.MethodGet},
	"/api/operations":              {http.MethodGet}, "/api/repositories": {http.MethodGet, http.MethodPost, http.MethodDelete},
	"/api/repository-creation-intents": {http.MethodGet, http.MethodDelete}, "/api/repository": {http.MethodGet},
	"/api/repository-connection-intents": {http.MethodGet, http.MethodDelete},
	"/api/dormant-recovery-jobs":         {http.MethodGet, http.MethodPost, http.MethodDelete},
	"/api/repository/schedules":          {http.MethodPut},
	"/api/repository/ownership":          {http.MethodGet, http.MethodPost},
	"/api/repository/password":           {http.MethodGet, http.MethodPost},
	"/api/repository/password/retry":     {http.MethodPost},
	"/api/repository/password/statuses":  {http.MethodGet},
	"/api/repository/credentials":        {http.MethodPut},
	"/api/repository/check":              {http.MethodPost}, "/api/repository/maintenance": {http.MethodPost},
	"/api/repository/vault-size": {http.MethodGet}, "/api/repository/vault-size/prepare": {http.MethodPost}, "/api/repository/snapshots": {http.MethodGet},
	"/api/snapshot/files": {http.MethodGet}, "/api/files/search": {http.MethodGet}, "/api/files/browse": {http.MethodGet},
	"/api/files/history": {http.MethodGet}, "/api/files/index/retry": {http.MethodPost}, "/api/snapshot": {http.MethodDelete},
	"/api/metadata/status": {http.MethodGet}, "/api/metadata/prepare": {http.MethodPost}, "/api/metadata/cache/reset": {http.MethodPost},
	"/api/restore": {http.MethodPost}, "/api/restore-selection": {http.MethodPost},
	downloadTicketPath:         {http.MethodPost},
	snapshotComparePath:        {http.MethodPost},
	"/api/repository/snapshot": {http.MethodPost}, "/api/jobs": {http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete},
	"/api/rclone/auth/start": {http.MethodPost}, "/api/rclone/auth/continue": {http.MethodPost},
	"/api/rclone/auth/status":  {http.MethodPost},
	"/api/rclone/auth/session": {http.MethodDelete}, "/api/rclone/auth/apply": {http.MethodPost},
	"/api/jobs/run": {http.MethodPost}, "/api/jobs/status": {http.MethodGet}, "/api/jobs/source": {http.MethodPost},
	"/api/jobs/enabled": {http.MethodPut}, "/api/engines": {http.MethodGet},
	"/api/vault-profile-sync": {http.MethodGet, http.MethodPost},
	"/api/engine":             {http.MethodGet}, "/api/logs": {http.MethodGet, http.MethodDelete},
	"/api/settings": {http.MethodGet, http.MethodPost}, "/api/settings/notification-urls/test": {http.MethodPost},
	"/api/settings/desktop-notification/test": {http.MethodPost},
}

func secureAPIRequest(w http.ResponseWriter, r *http.Request) bool {
	security := securityFromRequest(r)
	setSecurityHeaders(w.Header(), security)
	if !approvedHost(r.Host, security) {
		writeSecurityError(w, http.StatusForbidden, "request host is not permitted")
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		if !approvedOrigin(origin, security) {
			writeSecurityError(w, http.StatusForbidden, "request origin is not permitted")
			return false
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
	}
	if !approvedFetchMetadata(r, security) {
		writeSecurityError(w, http.StatusForbidden, "cross-site browser request is not permitted")
		return false
	}
	if r.Method == http.MethodOptions {
		if origin == "" {
			writeSecurityError(w, http.StatusForbidden, "preflight origin is required")
			return false
		}
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Replicaro-Client-UUID, X-Replicaro-Vault-Progress")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return false
	}
	// Deliberately use the existing installation UUID, not a second token/session
	// system. Replicaro does not promise isolation from other users of this host;
	// the HTML shell publishes this value. This check requires installation-aware
	// API clients, while Host/Origin/Fetch Metadata still guard browser requests.
	// Do not treat the UUID as a secret or weaken those independent checks.
	// OPTIONS above runs no application handler and cannot carry the eventual
	// request's custom header.
	if security.clientUUID == "" || len(r.Header.Values("X-Replicaro-Client-UUID")) != 1 || r.Header.Get("X-Replicaro-Client-UUID") != security.clientUUID {
		writeSecurityError(w, http.StatusForbidden, "installation UUID is missing or does not match")
		return false
	}
	if allowed, ok := endpointMethods[r.URL.Path]; ok && !methodAllowed(r.Method, allowed) {
		w.Header().Set("Allow", strings.Join(append(append([]string{}, allowed...), http.MethodOptions), ", "))
		writeSecurityError(w, http.StatusMethodNotAllowed, "method is not allowed")
		return false
	}
	if requestMayHaveJSONBody(r) {
		if err := requireJSONContentType(r); err != nil {
			writeSecurityError(w, http.StatusUnsupportedMediaType, err.Error())
			return false
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	}
	return true
}

// secureDownloadRequest checks the browser's request for a file download
// (downloadPath) and lets it through only with a valid ticket. It is the one
// route that doesn't need the X-Replicaro-Client-UUID header: the browser
// opens it itself to save the file and can't add a header. A one-time ticket from downloadTicketPath, a
// request that does carry the header, stands in for it. Only a page that
// could read that response has a ticket, and another website can neither send
// the header without a preflight this API refuses nor read our responses.
//
// Every other check stays: Host, Origin when the browser sends one, and Fetch
// Metadata, which is stricter here than approvedFetchMetadata: a request a
// browser labels cross-site is refused even for GET, before its ticket is
// looked at, so another website can't even use up a ticket. A request with
// no Fetch Metadata headers is accepted like any other API request (native
// clients and older browsers send none); it still needs a valid ticket. Only
// GET is accepted, with no OPTIONS preflight and no CORS headers. A request
// without a valid ticket (missing, unknown, used or expired) gets 403 and
// runs nothing: no engine, no vault lock, no operation record.
//
// Do not add another route here or accept the ticket anywhere else.
func secureDownloadRequest(w http.ResponseWriter, r *http.Request, redeem func(string) (downloadTicket, bool)) (downloadTicket, bool) {
	security := securityFromRequest(r)
	setSecurityHeaders(w.Header(), security)
	if !approvedHost(r.Host, security) {
		writeSecurityError(w, http.StatusForbidden, "request host is not permitted")
		return downloadTicket{}, false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !approvedOrigin(origin, security) {
		writeSecurityError(w, http.StatusForbidden, "request origin is not permitted")
		return downloadTicket{}, false
	}
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))) {
	case "", "same-origin", "same-site", "none":
	default:
		writeSecurityError(w, http.StatusForbidden, "cross-site browser request is not permitted")
		return downloadTicket{}, false
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeSecurityError(w, http.StatusMethodNotAllowed, "method is not allowed")
		return downloadTicket{}, false
	}
	tokens := r.URL.Query()["ticket"]
	if len(tokens) != 1 {
		writeSecurityError(w, http.StatusForbidden, "download ticket is missing, used or expired")
		return downloadTicket{}, false
	}
	ticket, ok := redeem(tokens[0])
	if !ok {
		writeSecurityError(w, http.StatusForbidden, "download ticket is missing, used or expired")
		return downloadTicket{}, false
	}
	return ticket, true
}

func methodAllowed(method string, allowed []string) bool {
	for _, candidate := range allowed {
		if method == candidate {
			return true
		}
	}
	return false
}

// Fetch Metadata is a browser signal, not authentication. Native clients that
// omit it remain supported; browsers explicitly reporting cross-site are denied.
func approvedFetchMetadata(r *http.Request, security requestSecurity) bool {
	site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if site == "" || site == "same-origin" || site == "same-site" || site == "none" {
		return true
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	// A browser can label a write cross-site when the page and the API use
	// different accepted origins, for example two configured LAN origins for
	// the same machine. Allow it only from an origin approvedOrigin accepts.
	return approvedOrigin(strings.TrimSpace(r.Header.Get("Origin")), security)
}

func setSecurityHeaders(header http.Header, security requestSecurity) {
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "DENY")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Content-Security-Policy", contentSecurityPolicy(security))
}

func contentSecurityPolicy(security requestSecurity) string {
	port := strconv.Itoa(security.endpoint.Port())
	connectSources := []string{
		"'self'",
		"http://127.0.0.1:" + port,
		"http://localhost:" + port,
	}
	return "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; object-src 'none'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src " + strings.Join(connectSources, " ")
}

// approvedHost accepts the exact loopback forms, or a Host naming one of the
// configured LAN hostnames with any port. The Host is taken as received from
// the reverse proxy; X-Forwarded-Host and Forwarded are deliberately ignored,
// since any client can set them and trusting them would let a request name a
// Host the proxy never saw. The proxy must pass the browser's Host through.
func approvedHost(host string, security requestSecurity) bool {
	host = strings.TrimSpace(host)
	return host != "" && (security.endpoint.HostAllowed(host) || security.lanOrigins.HostAllowed(host))
}

// approvedOrigin accepts the loopback origins, or exactly one of the
// configured LAN origins. Fetch Metadata's cross-site write fallback and the
// Access-Control-Allow-Origin echo both go through here, so with two LAN
// origins configured a page on one may write through the other (for example
// an IP-address origin and a hostname origin for the same machine). That
// widening is intended: every configured origin is the user's own proxy in
// front of this same Replicaro. Unconfigured origins are still rejected.
func approvedOrigin(origin string, security requestSecurity) bool {
	if security.lanOrigins.OriginAllowed(origin) {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Hostname() == "" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "localhost" && host != "127.0.0.1" {
		return false
	}
	port := parsed.Port()
	if port == "" {
		return false
	}
	return port == strconv.Itoa(security.endpoint.Port())
}

func securityFromRequest(r *http.Request) requestSecurity {
	if value, ok := r.Context().Value(securityContextKey{}).(requestSecurity); ok && value.endpoint.Port() > 0 {
		return value
	}
	return requestSecurity{endpoint: runtimeendpoint.Preferred()}
}

func withSecurity(r *http.Request, security requestSecurity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), securityContextKey{}, security))
}

func requestMayHaveJSONBody(r *http.Request) bool {
	return r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch
}

func requireJSONContentType(r *http.Request) error {
	if strings.TrimSpace(r.Header.Get("Content-Type")) == "" {
		return fmt.Errorf("Content-Type application/json is required")
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return fmt.Errorf("Content-Type application/json is required")
	}
	return nil
}

func writeSecurityError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + message + `"}`))
}
