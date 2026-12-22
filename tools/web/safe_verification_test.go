package web

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBlockedIPRejectsIPv6TransitionAndSpecialRanges(t *testing.T) {
	blocked := []string{
		"2002:7f00:0001::1", // 6to4 encapsulating 127.0.0.1
		"2001:0::1",         // Teredo
		"64:ff9b:1::1",      // RFC 8215 local-use NAT64
		"100::1",            // discard-only
		"fec0::1",           // deprecated site-local
	}
	for _, literal := range blocked {
		ip := net.ParseIP(literal)
		require.NotNil(t, ip, literal)
		require.True(t, blockedIP(ip), "expected %s to be blocked", literal)
	}
	// Public IPv6 remains permitted.
	require.False(t, blockedIP(net.ParseIP("2606:4700:4700::1111")))
}

func FuzzValidateURL(f *testing.F) {
	f.Add("https://example.com/docs")
	f.Add("http://127.0.0.1:8080/admin")
	f.Add("http://[::ffff:169.254.169.254]/latest")
	f.Add("file:///etc/passwd")
	f.Add("http://[2002:7f00:0001::]/")
	f.Fuzz(func(t *testing.T, raw string) {
		u, err := ValidateURL(raw)
		if err != nil {
			return
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			t.Fatalf("ValidateURL(%q) allowed scheme %q", raw, u.Scheme)
		}
		if ip := net.ParseIP(u.Hostname()); ip != nil && blockedIP(ip) {
			t.Fatalf("ValidateURL(%q) allowed blocked IP %s", raw, ip)
		}
	})
}
