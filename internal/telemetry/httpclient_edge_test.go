package telemetry

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestValidateExternalURL_RejectsUnparsableURL(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"http://[::1", "http://example.com/%zz", "http://exa mple.com/"} {
		if u, err := ValidateExternalURL(raw); err == nil || u != nil {
			t.Errorf("ValidateExternalURL(%q) = %v, %v, want an error", raw, u, err)
		}
	}
	if err := validateParsedExternalURL(nil); !errors.Is(err, ErrMissingHost) {
		t.Errorf("nil URL error = %v, want ErrMissingHost", err)
	}
}

// opaqueTransport is a default transport that cannot be cloned.
type opaqueTransport struct{ http.RoundTripper }

// The guard must not depend on http.DefaultTransport being a *http.Transport.
func TestNewSafeTransport_GuardsWithReplacedDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = opaqueTransport{original}

	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer server.Close()

	transport := newSafeTransport(net.DefaultResolver)
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedAddress) || hits != 0 {
		t.Errorf("loopback request: error %v, %d hits, want ErrBlockedAddress and none", err, hits)
	}
}

func TestSafeDialContext_RejectsAddressWithoutPort(t *testing.T) {
	t.Parallel()
	dial := safeDialContext(&net.Dialer{Timeout: safeDialTimeout}, stubResolver{ips: []netip.Addr{netip.MustParseAddr("8.8.8.8")}})
	conn, err := dial(t.Context(), "tcp", "example.com")
	if conn != nil {
		conn.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "split host port") {
		t.Errorf("error = %v, want a split error", err)
	}
}

func TestSameOriginHost_ComparesHostAndEffectivePort(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		from, to string
		want     bool
	}{
		{"https://a.test/x", "https://A.test:443/y", true},
		{"http://a.test", "http://a.test:80", true},
		{"http://a.test", "https://a.test", true},
		{"http://a.test:8080", "https://a.test", false},
		{"http://a.test", "https://a.test:8443", false},
		{"https://a.test", "http://a.test", false},
		{"https://a.test", "https://b.test", false},
		{"https://a.test", "ftp://a.test", false},
	} {
		from, fromErr := url.Parse(tt.from)
		to, toErr := url.Parse(tt.to)
		if fromErr != nil || toErr != nil {
			t.Fatal(fromErr, toErr)
		}
		if got := sameOriginHost(from, to); got != tt.want {
			t.Errorf("sameOriginHost(%s, %s) = %v, want %v", tt.from, tt.to, got, tt.want)
		}
		if sameOriginHost(nil, to) || sameOriginHost(from, nil) {
			t.Error("a missing URL counts as the same origin")
		}
	}
}
