package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrBlockedAddress is returned when a target resolves somewhere the agent must
// not reach.
var ErrBlockedAddress = errors.New("web: destination address is not permitted")

// blockedNets are the ranges an agent fetching a model-chosen URL must never
// reach. This is the tool most exposed to prompt injection: text the agent read
// from a third-party page can contain a URL, and without this the backend's own
// network is one tool call away.
var blockedNets = func() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",      // this network
		"10.0.0.0/8",     // private
		"100.64.0.0/10",  // CGNAT
		"127.0.0.0/8",    // loopback
		"169.254.0.0/16", // link-local, incl. cloud metadata
		"172.16.0.0/12",  // private
		"192.0.0.0/24",   // IETF protocol assignments
		"192.168.0.0/16", // private
		"198.18.0.0/15",  // benchmarking
		"224.0.0.0/4",    // multicast
		"240.0.0.0/4",    // reserved
		"::1/128",        // loopback
		"100::/64",       // discard-only (RFC 6666)
		"2001::/32",      // Teredo (encapsulates IPv4)
		"2002::/16",      // 6to4 (encapsulates IPv4)
		"64:ff9b::/96",   // NAT64 well-known prefix
		"64:ff9b:1::/48", // NAT64 local-use prefix (RFC 8215)
		"fc00::/7",       // unique local
		"fe80::/10",      // link-local
		"fec0::/10",      // deprecated site-local
		"ff00::/8",       // multicast
	}
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(c); err == nil {
			out = append(out, n)
		}
	}
	return out
}()

func blockedIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	// Normalise to 4-byte form first, so an IPv4-mapped IPv6 literal
	// (::ffff:127.0.0.1) is caught by the IPv4 rules. A ::ffff:0:0/96 entry in
	// the table would not work and must not be added: Go collapses that CIDR to
	// 0.0.0.0/0, which silently blocks every address.
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, n := range blockedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// SafeClient builds an http.Client that refuses to connect to a blocked
// address. The check lives in DialContext rather than before the request
// because that is the only place immune to DNS rebinding: the address actually
// dialled is the address checked, and a redirect gets the same treatment
// because it dials again.
func SafeClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ipa := range ips {
				if blockedIP(ipa.IP) {
					lastErr = fmt.Errorf("%w: %s resolves to %s", ErrBlockedAddress, host, ipa.IP)
					continue
				}
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipa.IP.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: %s has no permitted address", ErrBlockedAddress, host)
			}
			return nil, lastErr
		},
		MaxIdleConns:          20,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    false,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return checkScheme(req.URL)
		},
	}
}

// checkScheme rejects non-HTTP schemes, which a redirect could otherwise use to
// reach file:// or a custom handler.
func checkScheme(u *url.URL) error {
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("%w: scheme %q is not permitted", ErrBlockedAddress, u.Scheme)
	}
}

// ValidateURL performs the cheap, pre-dial checks: scheme, and an obviously
// blocked literal address. The authoritative check remains in the dialer.
func ValidateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("%q is not a valid URL: %w", raw, err)
	}
	if u.Scheme == "" {
		u, err = url.Parse("https://" + strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%q is not a valid URL: %w", raw, err)
		}
	}
	if err := checkScheme(u); err != nil {
		return nil, err
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%q has no host", raw)
	}
	if strings.EqualFold(host, "localhost") {
		return nil, fmt.Errorf("%w: localhost", ErrBlockedAddress)
	}
	if ip := net.ParseIP(host); ip != nil && blockedIP(ip) {
		return nil, fmt.Errorf("%w: %s", ErrBlockedAddress, host)
	}
	return u, nil
}

// IsBlocked reports whether err was a refusal to reach an address.
func IsBlocked(err error) bool { return errors.Is(err, ErrBlockedAddress) }
