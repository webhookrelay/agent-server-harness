package web

import (
	"strings"
	"testing"
)

// The agent may be handed a URL it read off a third-party page. These are the
// destinations it must never reach from inside the backend process.
func TestValidateURLRejectsInternalDestinations(t *testing.T) {
	blocked := []string{
		"http://localhost:8080/admin",
		"http://127.0.0.1/",
		"http://[::1]/",
		"http://169.254.169.254/latest/meta-data/", // cloud metadata
		"http://[fd00::1]/",                        // unique local
		"http://10.0.0.5/internal",                 // private
		"http://192.168.1.1/",                      // private
		"http://172.16.0.9/",                       // private
		"http://100.64.0.1/",                       // CGNAT
		"http://[::ffff:127.0.0.1]/",               // IPv4-mapped loopback
		"file:///etc/passwd",
		"gopher://example.com/",
	}
	for _, raw := range blocked {
		if _, err := ValidateURL(raw); err == nil {
			t.Errorf("%s was permitted", raw)
		}
	}
}

func TestValidateURLAllowsPublicDestinations(t *testing.T) {
	allowed := []string{
		"https://docs.stripe.com/webhooks",
		"https://shopify.dev/docs/api/admin-rest",
		"example.com/docs",
		"https://1.1.1.1/",
	}
	for _, raw := range allowed {
		u, err := ValidateURL(raw)
		if err != nil {
			t.Errorf("%s was blocked: %v", raw, err)
			continue
		}
		if !strings.HasPrefix(u.Scheme, "http") {
			t.Errorf("%s produced scheme %q", raw, u.Scheme)
		}
	}
}

// A hostname that resolves to a private address must be refused at dial time,
// not at parse time — that is the only check DNS rebinding cannot defeat.
func TestSafeClientRefusesHostnameResolvingToLoopback(t *testing.T) {
	client := SafeClient(0)
	// localhost.localdomain and similar resolve to 127.0.0.1 on most systems;
	// use the literal form the resolver will always answer for.
	_, err := client.Get("http://localhost./")
	if err == nil {
		t.Fatal("a hostname resolving to loopback was dialled")
	}
}

func TestBlockedIPCoversUnspecifiedAndMulticast(t *testing.T) {
	for _, raw := range []string{"0.0.0.0", "224.0.0.1", "255.255.255.255", "ff02::1"} {
		if _, err := ValidateURL("http://" + bracket(raw) + "/"); err == nil {
			t.Errorf("%s was permitted", raw)
		}
	}
}

func bracket(ip string) string {
	if strings.Contains(ip, ":") {
		return "[" + ip + "]"
	}
	return ip
}
