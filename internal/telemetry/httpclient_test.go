package telemetry

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var errTestBlockedHost = errors.New("host blocked")

type stubResolver struct {
	ips []netip.Addr
	err error
}

func (s stubResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	return s.ips, s.err
}

// hangingResolver never answers; it only returns once ctx is done.
type hangingResolver struct{}

func (hangingResolver) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestIsBlockedIP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		addr    netip.Addr
		blocked bool
	}{
		{"invalid zero addr", netip.Addr{}, true},
		{"ipv4 loopback", netip.MustParseAddr("127.0.0.1"), true},
		{"ipv4 loopback range", netip.MustParseAddr("127.255.255.254"), true},
		{"ipv6 loopback", netip.MustParseAddr("::1"), true},
		{"ipv4-mapped ipv6 loopback", netip.MustParseAddr("::ffff:127.0.0.1"), true},
		{"rfc1918 10/8", netip.MustParseAddr("10.0.0.1"), true},
		{"rfc1918 172.16/12", netip.MustParseAddr("172.16.0.1"), true},
		{"rfc1918 192.168/16", netip.MustParseAddr("192.168.1.1"), true},
		{"ipv6 ula fc00", netip.MustParseAddr("fc00::1"), true},
		{"ipv6 ula fd00", netip.MustParseAddr("fd12:3456::1"), true},
		{"cloud metadata 169.254.169.254", netip.MustParseAddr("169.254.169.254"), true},
		{"ipv4-mapped cloud metadata", netip.MustParseAddr("::ffff:169.254.169.254"), true},
		{"ipv6 link-local", netip.MustParseAddr("fe80::1"), true},
		{"cgnat start", netip.MustParseAddr("100.64.0.1"), true},
		{"cgnat end", netip.MustParseAddr("100.127.255.254"), true},
		{"ipv4-mapped cgnat", netip.MustParseAddr("::ffff:100.64.0.1"), true},
		{"ipv4 unspecified", netip.MustParseAddr("0.0.0.0"), true},
		{"ipv6 unspecified", netip.MustParseAddr("::"), true},
		{"ipv4 multicast", netip.MustParseAddr("224.0.0.1"), true},
		{"ipv6 multicast", netip.MustParseAddr("ff02::1"), true},
		{"ipv4 broadcast", netip.MustParseAddr("255.255.255.255"), true},
		{"ipv6 unspecified with zone", netip.MustParseAddr("::%lo"), true},
		{"ipv6 loopback with zone", netip.MustParseAddr("::1%lo"), true},
		{"ipv6 link-local with zone", netip.MustParseAddr("fe80::1%eth0"), true},
		{"public ipv6 with zone", netip.MustParseAddr("2606:4700:4700::1111%eth0"), true},
		{"ipv4 this-network", netip.MustParseAddr("0.1.2.3"), true},
		{"ipv4 protocol assignments", netip.MustParseAddr("192.0.0.192"), true},
		{"ipv4 benchmarking", netip.MustParseAddr("198.19.10.10"), true},
		{"ipv4 documentation 1", netip.MustParseAddr("192.0.2.1"), true},
		{"ipv4 documentation 2", netip.MustParseAddr("198.51.100.1"), true},
		{"ipv4 documentation 3", netip.MustParseAddr("203.0.113.1"), true},
		{"ipv4 former 6to4 relay", netip.MustParseAddr("192.88.99.1"), true},
		{"ipv4-compatible ipv6 loopback", netip.MustParseAddr("::127.0.0.1"), true},
		{"nat64 private", netip.MustParseAddr("64:ff9b::10.0.0.1"), true},
		{"nat64 cloud metadata", netip.MustParseAddr("64:ff9b::169.254.169.254"), true},
		{"nat64 local-use", netip.MustParseAddr("64:ff9b:1::10.0.0.1"), true},
		{"6to4 private", netip.MustParseAddr("2002:a00:1::1"), true},
		{"ipv6 site-local", netip.MustParseAddr("fec0::1"), true},
		{"ipv6 documentation 1", netip.MustParseAddr("2001:db8::1"), true},
		{"ipv6 documentation 2", netip.MustParseAddr("3fff::1"), true},
		{"ipv6 teredo", netip.MustParseAddr("2001::1"), true},
		{"public ipv4 google dns", netip.MustParseAddr("8.8.8.8"), false},
		{"public ipv4 cloudflare", netip.MustParseAddr("1.1.1.1"), false},
		{"public ipv4 example", netip.MustParseAddr("93.184.216.34"), false},
		{"public ipv6 cloudflare", netip.MustParseAddr("2606:4700:4700::1111"), false},
		{"public ipv6 google dns", netip.MustParseAddr("2001:4860:4860::8888"), false},
		{"ipv4-mapped public ipv4", netip.MustParseAddr("::ffff:8.8.8.8"), false},
		{"nat64 public ipv4", netip.MustParseAddr("64:ff9b::8.8.8.8"), false},
		{"6to4 public ipv4", netip.MustParseAddr("2002:808:808::1"), false},
		{"public ipv4 after this-network", netip.MustParseAddr("1.0.0.1"), false},
		{"public ipv4 after protocol assignments", netip.MustParseAddr("192.0.1.1"), false},
		{"public ipv4 after benchmarking", netip.MustParseAddr("198.20.0.1"), false},
		{"public ipv6 after protocol assignments", netip.MustParseAddr("2001:200::1"), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsBlockedIP(tc.addr); got != tc.blocked {
				t.Errorf("IsBlockedIP(%v) = %v, want %v", tc.addr, got, tc.blocked)
			}
		})
	}
}

func TestValidateExternalURL(t *testing.T) {
	t.Parallel()

	valid := []string{
		"http://example.com/feed.xml",
		"https://EXAMPLE.COM:8443/article?id=1",
	}
	for _, raw := range valid {
		if _, err := ValidateExternalURL(raw); err != nil {
			t.Errorf("ValidateExternalURL(%q) unexpected error: %v", raw, err)
		}
	}

	disallowedScheme := []string{
		"file:///etc/passwd",
		"ftp://example.com/file",
		"gopher://127.0.0.1/",
		"javascript:alert(1)",
		"//example.com/no-scheme",
	}
	for _, raw := range disallowedScheme {
		if _, err := ValidateExternalURL(raw); !errors.Is(err, ErrDisallowedScheme) {
			t.Errorf("ValidateExternalURL(%q) = %v, want ErrDisallowedScheme", raw, err)
		}
	}

	missingHost := []string{"http://", "https:///only-path"}
	for _, raw := range missingHost {
		if _, err := ValidateExternalURL(raw); !errors.Is(err, ErrMissingHost) {
			t.Errorf("ValidateExternalURL(%q) = %v, want ErrMissingHost", raw, err)
		}
	}
}

func TestResolveAndValidateHost(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// Literal private/metadata IPs are rejected without hitting the resolver.
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "::1"} {
		if _, err := resolveAndValidateHost(ctx, stubResolver{}, host); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("resolveAndValidateHost(%q) = %v, want ErrBlockedAddress", host, err)
		}
	}

	// DNS returning a mix of public and blocked IPs must be rejected.
	mixed := stubResolver{ips: []netip.Addr{
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("169.254.169.254"),
	}}
	if _, err := resolveAndValidateHost(ctx, mixed, "rebind.example"); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("mixed DNS response = %v, want ErrBlockedAddress", err)
	}

	// Empty resolution must be rejected.
	if _, err := resolveAndValidateHost(ctx, stubResolver{}, "empty.example"); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("empty DNS response = %v, want ErrBlockedAddress", err)
	}

	// Public-only resolution succeeds.
	pub := stubResolver{ips: []netip.Addr{netip.MustParseAddr("93.184.216.34")}}
	ips, err := resolveAndValidateHost(ctx, pub, "example.com")
	if err != nil || len(ips) != 1 {
		t.Errorf("public DNS response = (%v, %v), want 1 IP and nil err", ips, err)
	}
}

func TestNewSafeHTTPClient_BlocksLoopbackAndSchemes(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewSafeHTTPClient(5*time.Second, nil)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("loopback request error = %v, want ErrBlockedAddress", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("loopback server received %d hits, want 0", hits.Load())
	}

	// A zone must not hide the unspecified address, which connects to loopback.
	zoneURL := "http://[::%25lo]" + srv.URL[strings.LastIndex(srv.URL, ":"):]
	zoneReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, zoneURL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	zoneResp, err := client.Do(zoneReq)
	if zoneResp != nil {
		zoneResp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("zoned loopback request error = %v, want ErrBlockedAddress", err)
	}

	// Disallowed scheme rejected before dialing.
	fileReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "file:///etc/passwd", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	fileResp, err := client.Do(fileReq)
	if fileResp != nil {
		fileResp.Body.Close()
	}
	if !errors.Is(err, ErrDisallowedScheme) {
		t.Fatalf("file:// request error = %v, want ErrDisallowedScheme", err)
	}
}

func TestNewSafeTransport_IgnoresProxy(t *testing.T) {
	t.Parallel()

	// With a proxy, the dialer would only ever see the proxy's address.
	if newSafeTransport(net.DefaultResolver).Proxy != nil {
		t.Fatal("safe transport uses a proxy, so the target address is never checked")
	}
}

func TestSafeTransport_ChecksAddressBeingDialed(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()
	localURL := "http://localhost" + srv.URL[strings.LastIndex(srv.URL, ":"):]

	get := func(transport *http.Transport) (string, error) {
		defer transport.CloseIdleConnections()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, localURL, http.NoBody)
		if err != nil {
			return "", err
		}
		resp, err := (&http.Client{Transport: &safeRoundTripper{base: transport}}).Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}

	// DNS rebinding: the check gets a public address, the dialer's own lookup
	// of the same name gets loopback.
	public := stubResolver{ips: []netip.Addr{netip.MustParseAddr("93.184.216.34")}}
	if _, err := get(newSafeTransport(public)); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("rebinding request error = %v, want ErrBlockedAddress", err)
	}

	// The rest uses a dialer that does not check the address. A test server has
	// no public address, so this lets it stand in for an allowed host.
	unchecked := func(resolver ipResolver) *http.Transport {
		return &http.Transport{DialContext: safeDialContext(&net.Dialer{Timeout: 5 * time.Second}, resolver)}
	}

	// One non-public address in the answer is enough to refuse the host.
	mixed := stubResolver{ips: append(slices.Clone(public.ips), netip.MustParseAddr("169.254.169.254"))}
	if _, err := get(unchecked(mixed)); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("mixed answer request error = %v, want ErrBlockedAddress", err)
	}
	if hits.Load() != 0 {
		t.Errorf("loopback server received %d hits, want 0", hits.Load())
	}

	if body, err := get(unchecked(public)); err != nil || body != "hello" {
		t.Errorf("allowed request = (%q, %v), want hello", body, err)
	}
}

func TestRejectBlockedAddress(t *testing.T) {
	t.Parallel()

	for _, allowed := range []string{"93.184.216.34:443", "[2606:4700:4700::1111]:80"} {
		if err := rejectBlockedAddress(t.Context(), "tcp", allowed, nil); err != nil {
			t.Errorf("rejectBlockedAddress(%q) = %v, want nil", allowed, err)
		}
	}
	for _, blocked := range []string{"127.0.0.1:80", "[::]:80", "169.254.169.254:80", "[fe80::1%eth0]:80"} {
		if err := rejectBlockedAddress(t.Context(), "tcp", blocked, nil); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("rejectBlockedAddress(%q) = %v, want ErrBlockedAddress", blocked, err)
		}
	}
	// An empty host means the local machine.
	if err := rejectBlockedAddress(t.Context(), "tcp", ":80", nil); err == nil {
		t.Error("rejectBlockedAddress accepted an address without an IP")
	}
}

func TestSafeDialContext_BoundsLookupAndReportsTimeout(t *testing.T) {
	t.Parallel()

	client := &http.Client{Transport: &safeRoundTripper{base: &http.Transport{
		DialContext: safeDialContext(&net.Dialer{Timeout: 20 * time.Millisecond}, hangingResolver{}),
	}}}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://hanging.example/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	if ctx.Err() != nil {
		t.Fatal("the lookup outlived the dial timeout")
	}
	// Timeout looks at the concrete type of the transport's error, so this
	// also fails when an extra wrapper hides it.
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || !urlErr.Timeout() {
		t.Fatalf("hanging lookup error = %v, want a url.Error that reports a timeout", err)
	}
}

func TestNewSafeHTTPClient_ExtraURLCheckOnRedirect(t *testing.T) {
	t.Parallel()

	client := NewSafeHTTPClient(5*time.Second, func(u *url.URL) error {
		if u.Hostname() == "blocked.example.com" {
			return errTestBlockedHost
		}
		return nil
	})

	origReq, _ := http.NewRequest(http.MethodGet, "https://good.example.com/a", http.NoBody)
	redirReq, _ := http.NewRequest(http.MethodGet, "https://blocked.example.com/b", http.NoBody)
	if err := client.CheckRedirect(redirReq, []*http.Request{origReq}); !errors.Is(err, errTestBlockedHost) {
		t.Fatalf("CheckRedirect error = %v, want errTestBlockedHost", err)
	}

	fileRedir, _ := http.NewRequest(http.MethodGet, "file:///etc/passwd", http.NoBody)
	if err := client.CheckRedirect(fileRedir, []*http.Request{origReq}); !errors.Is(err, ErrDisallowedScheme) {
		t.Fatalf("CheckRedirect file:// error = %v, want ErrDisallowedScheme", err)
	}

	loop := slices.Repeat([]*http.Request{origReq}, maxRedirects)
	if err := client.CheckRedirect(origReq, loop); !errors.Is(err, ErrTooManyRedirects) {
		t.Fatalf("CheckRedirect after %d redirects = %v, want ErrTooManyRedirects", maxRedirects, err)
	}

	// The extra check is optional.
	if err := NewSafeHTTPClient(5*time.Second, nil).CheckRedirect(redirReq, []*http.Request{origReq}); err != nil {
		t.Fatalf("CheckRedirect without an extra check = %v, want nil", err)
	}
}

func TestNewHTTPClient_StripsSensitiveHeadersOnCrossHostRedirect(t *testing.T) {
	t.Parallel()

	var gotAPIKey, gotAuth, gotCookie, gotCustom string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-Api-Key")
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotCustom = r.Header.Get("X-Trace-Note")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/leaked", http.StatusFound)
	}))
	defer origin.Close()

	client := NewHTTPClient(5 * time.Second)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL+"/start", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", "fp-secret-key")
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("X-Trace-Note", "benign")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if gotAPIKey != "" {
		t.Errorf("X-Api-Key leaked on cross-host redirect: %q", gotAPIKey)
	}
	if gotAuth != "" {
		t.Errorf("Authorization leaked on cross-host redirect: %q", gotAuth)
	}
	if gotCookie != "" {
		t.Errorf("Cookie leaked on cross-host redirect: %q", gotCookie)
	}
	if gotCustom != "benign" {
		t.Errorf("non-sensitive header lost: got %q, want benign", gotCustom)
	}
}

func TestNewHTTPClient_PreservesAPIKeyOnSameHostRedirect(t *testing.T) {
	t.Parallel()

	var gotAPIKey string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, srv.URL+"/finish", http.StatusFound)
			return
		}
		gotAPIKey = r.Header.Get("X-Api-Key")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewHTTPClient(5 * time.Second)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/start", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", "fp-secret-key")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if gotAPIKey != "fp-secret-key" {
		t.Errorf("X-Api-Key on same-host redirect = %q, want fp-secret-key", gotAPIKey)
	}
}

func TestNewHTTPClient_RedirectLimit(t *testing.T) {
	t.Parallel()

	// Redirect loop stops at 10 redirects.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer srv.Close()

	client := NewHTTPClient(5 * time.Second)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/loop", http.NoBody)
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, ErrTooManyRedirects) {
		t.Fatalf("redirect loop error = %v, want ErrTooManyRedirects", err)
	}
}

func TestCheckRedirectDefault_Credentials(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		via  []string
		to   string
		keep bool
	}{
		{"same origin", []string{"https://api.example.com/a"}, "https://api.example.com/b", true},
		{"explicit default port", []string{"https://api.example.com/a"}, "https://API.example.com:443/b", true},
		{"https upgrade", []string{"http://api.example.com/a"}, "https://api.example.com/a", true},
		{"after https upgrade", []string{"http://api.example.com/a", "https://api.example.com/a"}, "https://api.example.com/b", true},
		{"https upgrade to other host", []string{"http://api.example.com/a"}, "https://cdn.example.com/a", false},
		{"https upgrade to other port", []string{"http://api.example.com/a"}, "https://api.example.com:8443/a", false},
		{"https upgrade from other port", []string{"http://api.example.com:8080/a"}, "https://api.example.com/a", false},
		{"http on the https port", []string{"http://api.example.com/a"}, "http://api.example.com:443/a", false},
		{"https on the http port", []string{"https://api.example.com:80/a"}, "https://api.example.com/a", false},
		{"https downgrade", []string{"https://api.example.com/a"}, "http://api.example.com/a", false},
		{"https downgrade on same port", []string{"https://api.example.com:8443/a"}, "http://api.example.com:8443/a", false},
		{"downgrade after upgrade", []string{"http://api.example.com/a", "https://api.example.com/a"}, "http://api.example.com/b", false},
		{"stays downgraded", []string{"https://api.example.com/a", "http://api.example.com/a"}, "http://api.example.com/b", false},
		{"other port", []string{"https://api.example.com/a"}, "https://api.example.com:8443/a", false},
		{"other host", []string{"https://api.example.com/a"}, "https://cdn.example.com/a", false},
		{"stays on other host", []string{"https://api.example.com/a", "https://evil.example.net/"}, "https://evil.example.net/b", false},
		{"back from other host", []string{"https://api.example.com/a", "https://evil.example.net/"}, "https://api.example.com/b", false},
		{
			"later hop after other host",
			[]string{"https://api.example.com/a", "https://evil.example.net/", "https://api.example.com/b"},
			"https://api.example.com/b/", false,
		},
		{"host that only lowercases to the same name", []string{"https://api.example.com/a"}, "https://ap\u0130.example.com/a", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			via := make([]*http.Request, len(tc.via))
			for i, raw := range tc.via {
				via[i], _ = http.NewRequest(http.MethodGet, raw, http.NoBody)
			}
			req, _ := http.NewRequest(http.MethodGet, tc.to, http.NoBody)
			for _, h := range sensitiveHeaders {
				req.Header.Set(h, "secret")
			}
			if err := checkRedirectDefault(req, via); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, h := range sensitiveHeaders {
				if kept := req.Header.Get(h) != ""; kept != tc.keep {
					t.Errorf("%s kept = %v, want %v", h, kept, tc.keep)
				}
			}
		})
	}
}
