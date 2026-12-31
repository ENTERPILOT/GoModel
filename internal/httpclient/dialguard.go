package httpclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/enterpilot/gomodel/egress"
)

var (
	// ErrNonPublicAddress refuses a connection to a loopback, private,
	// carrier-grade NAT, or other non-public address.
	ErrNonPublicAddress = errors.New("refusing to connect to a non-public address")

	// ErrLinkLocalAddress refuses a connection to a link-local (including cloud
	// instance metadata), unspecified, multicast, or reserved address.
	ErrLinkLocalAddress = errors.New("refusing to connect to a link-local or reserved address")

	// ErrUnguardableTransport refuses a request when a client's transport
	// cannot be wrapped with a dial guard.
	ErrUnguardableTransport = errors.New("guarded requests require an *http.Transport to check dialed addresses")
)

const destinationResolveTimeout = 2 * time.Second

// alwaysBlockedPrefixes are address ranges no admin-managed upstream or proxy
// may ever dial, even when configured with the master key: "this network"
// (0.0.0.0/8, which routes to localhost on Linux), IPv4/IPv6 link-local and
// cloud instance metadata (169.254.0.0/16, fe80::/10, AWS IPv6 IMDS
// fd00:ec2::254), and IPv4 future-use reserved space (240.0.0.0/4).
var alwaysBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
}

// nonPublicPrefixes are non-public ranges netip's built-in predicates do not
// classify as private or loopback.
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // Carrier-grade NAT (RFC 6598, Alibaba IMDS 100.100.100.200)
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("100::/64"),
}

var (
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
)

// lookupOverride allows tests to deterministically control hostname resolution
// for both save-time validation and dial-time rebinding checks.
var lookupOverride atomic.Pointer[func(context.Context, string, string) ([]netip.Addr, error)]

func resolveHostIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if fn := lookupOverride.Load(); fn != nil {
		return (*fn)(ctx, "ip", host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// SetLookupNetIPForTest overrides hostname resolution used by destination
// validation and dial guards until the returned restore function is called.
func SetLookupNetIPForTest(fn func(context.Context, string, string) ([]netip.Addr, error)) (restore func()) {
	previous := lookupOverride.Swap(&fn)
	return func() {
		lookupOverride.Store(previous)
	}
}

// DialGuardPolicy controls which resolved IP addresses an outbound HTTP
// transport may connect to.
type DialGuardPolicy struct {
	// PublicOnly refuses loopback, RFC 1918 private, carrier-grade NAT
	// (100.64.0.0/10), unique-local IPv6, and other non-public addresses in
	// addition to link-local, unspecified, multicast, and reserved ranges
	// which are always refused.
	PublicOnly bool

	// TrustProxy allows dialing an operator-configured proxy (from environment
	// variables or an installed ProxySelector) on a private or loopback
	// address while still checking the HTTP request's target host against
	// PublicOnly and still refusing link-local or reserved addresses for the
	// proxy itself. Leave false when the proxy URL itself was supplied by a
	// restricted admin caller.
	TrustProxy bool
}

// IsAlwaysBlockedIP reports whether ip is link-local (including cloud metadata
// endpoints), unspecified, multicast, or in a reserved range that no
// admin-managed upstream may target.
func IsAlwaysBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.WithZone("").Unmap()
	if v4, ok := embeddedNAT64IPv4(ip); ok {
		return IsAlwaysBlockedIP(v4)
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	for _, prefix := range alwaysBlockedPrefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// IsPublicIP reports whether ip is a globally routable public unicast address.
func IsPublicIP(ip netip.Addr) bool {
	if IsAlwaysBlockedIP(ip) {
		return false
	}
	ip = ip.WithZone("").Unmap()
	if _, ok := embeddedNAT64IPv4(ip); ok {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || !ip.IsGlobalUnicast() {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func embeddedNAT64IPv4(ip netip.Addr) (netip.Addr, bool) {
	if !ip.Is6() {
		return netip.Addr{}, false
	}
	if !nat64WellKnown.Contains(ip) && !nat64Local.Contains(ip) {
		return netip.Addr{}, false
	}
	raw := ip.As16()
	return netip.AddrFrom4([4]byte(raw[12:16])), true
}

func (p DialGuardPolicy) checkIP(host string, ip netip.Addr, viaTrustedProxy bool) error {
	if IsAlwaysBlockedIP(ip) {
		return fmt.Errorf("%w: %s resolves to %s", ErrLinkLocalAddress, host, ip.WithZone("").Unmap())
	}
	if p.PublicOnly && !viaTrustedProxy && !IsPublicIP(ip) {
		return fmt.Errorf("%w: %s resolves to %s", ErrNonPublicAddress, host, ip.WithZone("").Unmap())
	}
	return nil
}

// ValidateEndpointURL checks that rawURL is an http or https URL whose host is
// permitted under publicOnly (always refusing link-local, metadata,
// unspecified, multicast, and reserved addresses, and refusing loopback,
// private, and CGNAT addresses when publicOnly is true). Error messages never
// echo userinfo, paths, or query strings.
func ValidateEndpointURL(ctx context.Context, rawURL string, publicOnly bool) error {
	host, err := parseHTTPDestinationHost(rawURL)
	if err != nil {
		return err
	}
	return ValidateDestinationHost(ctx, host, publicOnly)
}

// ValidateStaticEndpointURL checks an http or https URL syntactically (literal
// IPs and localhost names) without performing a DNS lookup.
func ValidateStaticEndpointURL(rawURL string, publicOnly bool) error {
	host, err := parseHTTPDestinationHost(rawURL)
	if err != nil {
		return err
	}
	_, err = validateStaticHost(host, publicOnly)
	return err
}

func parseHTTPDestinationHost(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", errors.New("URL is not valid")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("URL scheme must be http or https")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return "", errors.New("URL must include a host")
	}
	return host, nil
}

// ValidateDestinationHost checks whether host may be targeted by an
// admin-managed upstream or proxy, checking literal IPs (standard and legacy
// numeric notations), localhost domains, and DNS resolution.
func ValidateDestinationHost(ctx context.Context, host string, publicOnly bool) error {
	clean, err := validateStaticHost(host, publicOnly)
	if err != nil || clean == "" {
		return err
	}
	// RFC 6761 reserves .invalid as non-resolvable; skip live DNS so offline
	// and unit-test placeholders do not wait on broken resolvers unless a test
	// installed an explicit lookup override.
	if strings.HasSuffix(clean, ".invalid") && lookupOverride.Load() == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resolveCtx, cancel := context.WithTimeout(ctx, destinationResolveTimeout)
	defer cancel()
	ips, err := resolveHostIPs(resolveCtx, clean)
	if err != nil {
		return nil
	}
	policy := DialGuardPolicy{PublicOnly: publicOnly}
	for _, ip := range ips {
		if err := policy.checkIP(host, ip, false); err != nil {
			return err
		}
	}
	return nil
}

// validateStaticHost checks literal IPs, legacy numeric IPv4 forms, and
// localhost domains without DNS. It returns the normalized domain name when a
// DNS check should still run, or "" when the static check settled the answer.
func validateStaticHost(rawHost string, publicOnly bool) (string, error) {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return "", errors.New("URL must include a host")
	}
	policy := DialGuardPolicy{PublicOnly: publicOnly}
	if ip, ok, invalid := parseHostIP(host); invalid {
		return "", errors.New("URL host is not a valid IP address")
	} else if ok {
		return "", policy.checkIP(host, ip, false)
	}
	clean := strings.ToLower(strings.TrimSuffix(host, "."))
	if clean == "" {
		return "", errors.New("URL must include a host")
	}
	if isLoopbackDomain(clean) {
		if publicOnly {
			return "", fmt.Errorf("%w: %s", ErrNonPublicAddress, host)
		}
		return "", nil
	}
	return clean, nil
}

func isLoopbackDomain(cleanHost string) bool {
	return cleanHost == "localhost" || strings.HasSuffix(cleanHost, ".localhost")
}

// parseHostIP parses standard IPv4/IPv6 literals as well as legacy inet_aton
// numeric IPv4 forms (decimal integers, octal, hex, and shorthand a.b / a.b.c).
// invalid reports an all-numeric/hex dotted form whose components overflow IPv4.
func parseHostIP(host string) (addr netip.Addr, ok, invalid bool) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip, true, false
	}
	clean := strings.ToLower(strings.TrimSuffix(host, "."))
	if clean == "" || strings.Contains(clean, ":") {
		return netip.Addr{}, false, false
	}
	parts := strings.Split(clean, ".")
	for _, part := range parts {
		if !isNumericOrHexLabel(part) {
			return netip.Addr{}, false, false
		}
	}
	if len(parts) > 4 {
		return netip.Addr{}, false, true
	}
	var nums [4]uint64
	for i, part := range parts {
		val, err := parseInetAtonPart(part)
		if err != nil {
			return netip.Addr{}, false, true
		}
		nums[i] = val
	}
	for i := 0; i < len(parts)-1; i++ {
		if nums[i] > 0xff {
			return netip.Addr{}, false, true
		}
	}
	maxLast := uint64(1)<<(8*(5-len(parts))) - 1
	if nums[len(parts)-1] > maxLast {
		return netip.Addr{}, false, true
	}
	var packed uint64
	for i := 0; i < len(parts)-1; i++ {
		packed |= nums[i] << (8 * (3 - i))
	}
	packed |= nums[len(parts)-1]
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], packed)
	return netip.AddrFrom4([4]byte(raw[4:8])), true, false
}

func isNumericOrHexLabel(label string) bool {
	if label == "" {
		return false
	}
	if strings.HasPrefix(label, "0x") {
		if len(label) == 2 {
			return false
		}
		for i := 2; i < len(label); i++ {
			c := label[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(label); i++ {
		if label[i] < '0' || label[i] > '9' {
			return false
		}
	}
	return true
}

func parseInetAtonPart(part string) (uint64, error) {
	if strings.HasPrefix(part, "0x") {
		return strconv.ParseUint(part[2:], 16, 32)
	}
	if len(part) > 1 && part[0] == '0' {
		return strconv.ParseUint(part[1:], 8, 32)
	}
	return strconv.ParseUint(part, 10, 32)
}

type dialGuard struct {
	policy      DialGuardPolicy
	dialTimeout time.Duration
	keepAlive   time.Duration
	proxies     sync.Map
}

func newDialGuard(policy DialGuardPolicy, dialTimeout, keepAlive time.Duration) *dialGuard {
	return &dialGuard{
		policy:      policy,
		dialTimeout: dialTimeout,
		keepAlive:   keepAlive,
	}
}

func (g *dialGuard) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	viaTrustedProxy := false
	if g.policy.TrustProxy {
		_, viaTrustedProxy = g.proxies.Load(strings.ToLower(address))
	}
	if ip, ok, invalid := parseHostIP(host); invalid {
		return nil, fmt.Errorf("%w: %s", ErrNonPublicAddress, host)
	} else if ok {
		if err := g.policy.checkIP(host, ip, viaTrustedProxy); err != nil {
			return nil, err
		}
		// Canonicalize legacy numeric IPv4 notations so downstream dialers connect
		// to the exact address that passed checkIP.
		address = net.JoinHostPort(ip.String(), port)
	} else if clean := strings.ToLower(strings.TrimSuffix(host, ".")); isLoopbackDomain(clean) {
		if g.policy.PublicOnly && !viaTrustedProxy {
			return nil, fmt.Errorf("%w: %s", ErrNonPublicAddress, host)
		}
	}

	if egress.Installed() {
		if _, isIP, _ := parseHostIP(host); !isIP {
			clean := strings.ToLower(strings.TrimSuffix(host, "."))
			if ips, err := resolveHostIPs(ctx, clean); err == nil {
				for _, ip := range ips {
					if err := g.policy.checkIP(host, ip, viaTrustedProxy); err != nil {
						return nil, err
					}
				}
			}
		}
		return egress.DialContext(ctx, network, address)
	}

	if override := lookupOverride.Load(); override != nil {
		if _, isIP, _ := parseHostIP(host); !isIP {
			clean := strings.ToLower(strings.TrimSuffix(host, "."))
			ips, err := (*override)(ctx, "ip", clean)
			if err != nil {
				return nil, fmt.Errorf("resolve %s: %w", host, err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("resolve %s: no addresses", host)
			}
			for _, ip := range ips {
				if err := g.policy.checkIP(host, ip, viaTrustedProxy); err != nil {
					return nil, err
				}
			}
			address = net.JoinHostPort(ips[0].String(), port)
		}
	}

	dialer := &net.Dialer{Timeout: g.dialTimeout, KeepAlive: g.keepAlive}
	dialer.Control = func(_, resolved string, _ syscall.RawConn) error {
		addr, err := netip.ParseAddrPort(resolved)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrNonPublicAddress, host)
		}
		return g.policy.checkIP(host, addr.Addr(), viaTrustedProxy)
	}
	return dialer.DialContext(ctx, network, address)
}

func (g *dialGuard) proxy(next func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	if next == nil {
		return nil
	}
	return func(req *http.Request) (*url.URL, error) {
		proxyURL, err := next(req)
		if err != nil || proxyURL == nil {
			return proxyURL, err
		}
		if err := g.checkTarget(req.Context(), req.URL.Hostname()); err != nil {
			return nil, err
		}
		if g.policy.TrustProxy {
			g.proxies.Store(proxyDialAddress(proxyURL), struct{}{})
		}
		return proxyURL, nil
	}
}

func (g *dialGuard) checkTarget(ctx context.Context, rawHost string) error {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return fmt.Errorf("%w: missing host", ErrNonPublicAddress)
	}
	if ip, ok, invalid := parseHostIP(host); invalid {
		return fmt.Errorf("%w: %s", ErrNonPublicAddress, host)
	} else if ok {
		return g.policy.checkIP(host, ip, false)
	}
	clean := strings.ToLower(strings.TrimSuffix(host, "."))
	if isLoopbackDomain(clean) && g.policy.PublicOnly {
		return fmt.Errorf("%w: %s", ErrNonPublicAddress, host)
	}
	ips, err := resolveHostIPs(ctx, clean)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("resolve %s: no addresses", host)
	}
	for _, ip := range ips {
		if err := g.policy.checkIP(host, ip, false); err != nil {
			return err
		}
	}
	return nil
}

func proxyDialAddress(proxyURL *url.URL) string {
	port := proxyURL.Port()
	if port == "" {
		switch strings.ToLower(proxyURL.Scheme) {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	return strings.ToLower(net.JoinHostPort(proxyURL.Hostname(), port))
}

// GuardClient returns a shallow copy of base whose underlying *http.Transport
// enforces policy on every dialed connection and proxy target. The guarded
// transport tracks TLS trust reloads on clients built by this package.
func GuardClient(base *http.Client, policy DialGuardPolicy) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	defaults := DefaultConfig()
	clone := *base
	clone.Transport = &guardedClientTransport{
		base:  base,
		guard: newDialGuard(policy, defaults.DialTimeout, defaults.KeepAlive),
	}
	return &clone
}

type guardedClientTransport struct {
	base  *http.Client
	guard *dialGuard

	mu      sync.Mutex
	source  *http.Transport
	guarded *http.Transport
}

func (t *guardedClientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	transport, err := t.transport()
	if err != nil {
		return nil, err
	}
	return transport.RoundTrip(req)
}

func (t *guardedClientTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.guarded != nil {
		t.guarded.CloseIdleConnections()
	}
}

func (t *guardedClientTransport) transport() (*http.Transport, error) {
	source, err := unwrapBaseTransport(t.base)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.guarded != nil && t.source == source {
		return t.guarded, nil
	}
	if t.guarded != nil {
		t.guarded.CloseIdleConnections()
	}
	guarded := source.Clone()
	guarded.DialContext = t.guard.dial
	guarded.DialTLS = nil //nolint:staticcheck // SA1019: clear legacy TLS dialers so they cannot bypass DialContext.
	guarded.DialTLSContext = nil
	guarded.Proxy = t.guard.proxy(source.Proxy)
	t.source, t.guarded = source, guarded
	return guarded, nil
}

func unwrapBaseTransport(client *http.Client) (*http.Transport, error) {
	if transport, ok := CurrentTransport(client); ok {
		return transport, nil
	}
	switch transport := client.Transport.(type) {
	case nil:
		if def, ok := http.DefaultTransport.(*http.Transport); ok {
			return def, nil
		}
	case *http.Transport:
		return transport, nil
	}
	return nil, fmt.Errorf("%w: %T", ErrUnguardableTransport, client.Transport)
}
