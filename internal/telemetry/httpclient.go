package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const (
	maxRedirects      = 10
	safeDialTimeout   = 10 * time.Second // for the address check, then again for the dial
	safeDialKeepAlive = 30 * time.Second
	schemeHTTP        = "http"
	schemeHTTPS       = "https"
	portHTTP          = "80"
	portHTTPS         = "443"
)

var (
	// ErrTooManyRedirects is returned when an HTTP client exceeds the redirect limit.
	ErrTooManyRedirects = errors.New("stopped after 10 redirects")

	// ErrDisallowedScheme is returned when an outbound URL uses a scheme other than http or https.
	ErrDisallowedScheme = errors.New("disallowed URL scheme")

	// ErrMissingHost is returned when an outbound URL has no hostname.
	ErrMissingHost = errors.New("URL missing host")

	// ErrBlockedAddress is returned when an outbound connection targets a non-public IP address.
	ErrBlockedAddress = errors.New("blocked non-public IP address")

	sensitiveHeaders = []string{"X-Api-Key", "Authorization", "Cookie"}

	// globalIPv6Prefix is the only range IANA assigns global unicast IPv6
	// addresses from.
	globalIPv6Prefix = netip.MustParsePrefix("2000::/3")

	// nat64Prefix (RFC 6052) and sixToFourPrefix (RFC 3056) hold addresses that
	// stand for an IPv4 address, see embeddedIPv4.
	nat64Prefix     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFourPrefix = netip.MustParsePrefix("2002::/16")

	// blockedPrefixes are the ranges that the IANA special-purpose registries
	// do not list as globally reachable, beyond those the netip.Addr methods
	// and globalIPv6Prefix already rule out.
	blockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
		netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
		netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // documentation
		netip.MustParsePrefix("192.88.99.0/24"),  // former 6to4 relays
		netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // documentation
		netip.MustParsePrefix("203.0.113.0/24"),  // documentation
		netip.MustParsePrefix("240.0.0.0/4"),     // reserved, broadcast
		netip.MustParsePrefix("2001::/23"),       // IETF protocol assignments, Teredo
		netip.MustParsePrefix("2001:db8::/32"),   // documentation
		netip.MustParsePrefix("3fff::/20"),       // documentation
	}
)

type ipResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

type safeRoundTripper struct {
	base http.RoundTripper
}

func (s *safeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := validateParsedExternalURL(req.URL); err != nil {
		return nil, err
	}
	return s.base.RoundTrip(req) //nolint:wrapcheck // url.Error.Timeout and otelhttp's error.type look at the concrete error type
}

// NewHTTPClient returns an *http.Client whose Transport is wrapped with
// otelhttp.NewTransport so all outbound HTTP calls emit client spans, and
// whose CheckRedirect strips sensitive credentials on cross-host redirects.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     otelhttp.NewTransport(http.DefaultTransport),
		CheckRedirect: checkRedirectDefault,
	}
}

// NewSafeHTTPClient returns an *http.Client for fetching untrusted external
// URLs. It restricts requests and redirects to http/https, blocks connections
// to non-public IP ranges by checking both the host's DNS answer and the
// address of every connection attempt (preventing DNS rebinding), strips
// sensitive headers on cross-host redirects, and runs extraURLCheck on
// redirect targets when provided. It ignores HTTP_PROXY and HTTPS_PROXY.
func NewSafeHTTPClient(timeout time.Duration, extraURLCheck func(*url.URL) error) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: otelhttp.NewTransport(&safeRoundTripper{base: newSafeTransport(net.DefaultResolver)}),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if err := checkRedirectDefault(req, via); err != nil {
				return err
			}
			if err := validateParsedExternalURL(req.URL); err != nil {
				return err
			}
			if extraURLCheck != nil {
				return extraURLCheck(req.URL)
			}
			return nil
		},
	}
}

// newSafeTransport returns the default transport's settings with a dialer that
// refuses non-public addresses.
func newSafeTransport(resolver ipResolver) *http.Transport {
	transport := cloneDefaultTransport()
	// Through a proxy the dialer would check the proxy's address, while the
	// proxy connects to whatever the URL names.
	transport.Proxy = nil
	transport.DialContext = safeDialContext(&net.Dialer{
		Timeout:        safeDialTimeout,
		KeepAlive:      safeDialKeepAlive,
		ControlContext: rejectBlockedAddress,
	}, resolver)
	return transport
}

// ValidateExternalURL parses rawURL and ensures it uses an http or https
// scheme with a non-empty hostname.
func ValidateExternalURL(rawURL string) (*url.URL, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}
	if err := validateParsedExternalURL(parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

// IsBlockedIP reports whether addr falls in a loopback, private (RFC1918 /
// ULA), link-local (including cloud metadata 169.254.169.254), CGNAT
// (100.64.0.0/10), multicast, unspecified, or reserved IP range. An
// IPv4-mapped, NAT64 or 6to4 address is judged by the IPv4 address in it.
func IsBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = embeddedIPv4(addr.Unmap())
	// This also refuses every IPv6 address with a zone, such as "::%lo": no
	// Prefix contains one.
	if addr.Is6() && !globalIPv6Prefix.Contains(addr) {
		return true
	}
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsMulticast() ||
		slices.ContainsFunc(blockedPrefixes, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// embeddedIPv4 returns the IPv4 address that a gateway translates a NAT64 or
// 6to4 address to. Other addresses are returned unchanged.
func embeddedIPv4(addr netip.Addr) netip.Addr {
	b := addr.As16()
	switch {
	case nat64Prefix.Contains(addr):
		return netip.AddrFrom4([4]byte(b[12:16]))
	case sixToFourPrefix.Contains(addr):
		return netip.AddrFrom4([4]byte(b[2:6]))
	default:
		return addr
	}
}

func validateParsedExternalURL(u *url.URL) error {
	if u == nil {
		return ErrMissingHost
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != schemeHTTP && scheme != schemeHTTPS {
		return fmt.Errorf("%w: %q", ErrDisallowedScheme, u.Scheme)
	}
	if u.Hostname() == "" {
		return ErrMissingHost
	}
	return nil
}

func cloneDefaultTransport() *http.Transport {
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		return base.Clone()
	}
	return &http.Transport{}
}

// safeDialContext returns a DialContext that rejects a host when any of its
// addresses is non-public, then lets dialer connect by name. That keeps
// net.Dialer's address handling: IPv6 and IPv4 are raced and its timeout is
// shared between the addresses, so unreachable ones cannot use it all up.
//
// The dialer resolves the name itself and could get a different answer, so it
// needs rejectBlockedAddress as its ControlContext. It also needs a Timeout.
func safeDialContext(
	dialer *net.Dialer,
	resolver ipResolver,
) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("split host port %q: %w", addr, err)
		}

		// http.Transport dials with a context detached from the request's, so
		// nothing else would bound this lookup.
		lookupCtx, cancel := context.WithTimeout(ctx, dialer.Timeout)
		_, err = resolveAndValidateHost(lookupCtx, resolver, host)
		cancel()
		if err != nil {
			return nil, err
		}

		// Already a *net.OpError naming the address. Its type matters, see RoundTrip.
		return dialer.DialContext(ctx, network, addr)
	}
}

// rejectBlockedAddress is a net.Dialer ControlContext hook. It runs before each
// connection attempt with the IP address about to be connected to.
func rejectBlockedAddress(_ context.Context, _, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("parse dial address %q: %w", address, err)
	}
	if IsBlockedIP(addrPort.Addr()) {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, addrPort.Addr())
	}
	return nil
}

func resolveAndValidateHost(ctx context.Context, resolver ipResolver, host string) ([]netip.Addr, error) {
	var ips []netip.Addr
	if parsedIP, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{parsedIP}
	} else {
		resolved, lookupErr := resolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, lookupErr // a *net.DNSError naming the host; see RoundTrip about its type
		}
		ips = resolved
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: no addresses for %q", ErrBlockedAddress, host)
	}
	for _, ip := range ips {
		if IsBlockedIP(ip) {
			return nil, fmt.Errorf("%w: %s resolved to %s", ErrBlockedAddress, host, ip)
		}
	}
	return ips, nil
}

func checkRedirectDefault(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return ErrTooManyRedirects
	}
	if shouldStripSensitiveHeaders(via, req.URL) {
		for _, h := range sensitiveHeaders {
			req.Header.Del(h)
		}
	}
	return nil
}

// shouldStripSensitiveHeaders reports whether any hop from the first request to
// target left its origin or dropped https. It looks at every hop because
// net/http copies the first request's headers onto each new one, so a header
// removed on one hop would be back on the next.
func shouldStripSensitiveHeaders(via []*http.Request, target *url.URL) bool {
	for i, req := range via {
		next := target
		if i+1 < len(via) {
			next = via[i+1].URL
		}
		if !sameOriginHost(req.URL, next) || isHTTPSDowngrade(req.URL, next) {
			return true
		}
	}
	return false
}

// sameOriginHost reports whether a redirect from one URL to another stays on
// the same host and port. An upgrade from http on port 80 to https on port 443
// counts as staying: the host already has the credentials, and a server that
// sends its plain-http base URL to https still needs them.
func sameOriginHost(from, to *url.URL) bool {
	if from == nil || to == nil || !strings.EqualFold(from.Hostname(), to.Hostname()) {
		return false
	}
	fromPort, toPort := effectivePort(from), effectivePort(to)
	isUpgrade := strings.EqualFold(from.Scheme, schemeHTTP) && fromPort == portHTTP &&
		strings.EqualFold(to.Scheme, schemeHTTPS) && toPort == portHTTPS
	return fromPort == toPort || isUpgrade
}

func isHTTPSDowngrade(from, to *url.URL) bool {
	if from == nil || to == nil {
		return false
	}
	return strings.EqualFold(from.Scheme, schemeHTTPS) && !strings.EqualFold(to.Scheme, schemeHTTPS)
}

// effectivePort returns the URL's port, or its scheme's default if it has none.
func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case schemeHTTP:
		return portHTTP
	case schemeHTTPS:
		return portHTTPS
	default:
		return ""
	}
}
