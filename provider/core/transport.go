package core

import (
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/GrayCodeAI/relay/internal/buildversion"
	"github.com/GrayCodeAI/relay/internal/probehttp"
)

// DefaultTimeout is the default end-to-end HTTP timeout for provider clients.
const DefaultTimeout = 10 * time.Minute

// Version is set by the root relay package's init() from the VERSION file
// (via the provider runtime's SetVersion). Its default is generated from VERSION.
var Version = buildversion.Version

// SetVersion wires the canonical version into this package.
func SetVersion(v string) { Version = v }

// UserAgent returns the User-Agent string for HTTP requests, incorporating RFC
// 9110 attribution and any validated RELAY_USER_AGENT_SUFFIX / DSH_USER_AGENT_SUFFIX.
func UserAgent() string {
	if hdrs, err := AttributionHeaders(nil); err == nil {
		if ua := hdrs["user-agent"]; ua != "" {
			return ua
		}
	}
	return "relay/" + Version
}

var (
	sharedTransport *http.Transport
	transportOnce   sync.Once
)

// defaultTransport returns a singleton http.Transport configured for
// connection reuse across all provider clients. Reusing a single transport
// avoids per-provider connection pools and reduces latency through keep-alive.
func defaultTransport() *http.Transport {
	transportOnce.Do(func() {
		sharedTransport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   20,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	})
	return sharedTransport
}

// CloseIdleConnections closes idle connections in the shared pool.
// Call during graceful shutdown.
func CloseIdleConnections() {
	defaultTransport().CloseIdleConnections()
}

// NewPooledHTTPClient creates an *http.Client with the shared connection pool
// transport and the given timeout. All providers should use this instead of
// constructing raw *http.Client literals.
func NewPooledHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     defaultTransport(),
		CheckRedirect: probehttp.DropKeysOnRedirect,
	}
}
