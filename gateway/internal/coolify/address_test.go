package coolify

import "testing"

func TestIsPublicIPv4(t *testing.T) {
	for _, s := range []string{"203.0.113.9", "8.8.8.8", "199.91.221.47"} {
		if !IsPublicIPv4(s) {
			t.Fatalf("expected public: %q", s)
		}
	}
	for _, s := range []string{"", "10.0.0.1", "192.168.1.1", "172.16.0.1", "127.0.0.1", "169.254.1.1", "host.docker.internal", "2001:db8::1", "not-an-ip"} {
		if IsPublicIPv4(s) {
			t.Fatalf("expected not public: %q", s)
		}
	}
}

func TestServerHost(t *testing.T) {
	if h := ServerHost("server.finitecomplexity.com"); h != "server.finitecomplexity.com" {
		t.Fatalf("h=%q", h)
	}
	for _, s := range []string{"10.0.0.1", "2001:db8::1", "host.docker.internal", "localhost", "banana", "http://x.com", "a b.com", "db.internal", "x.local", "cb.test"} {
		if h := ServerHost(s); h != "" {
			t.Fatalf("expected empty for %q, got %q", s, h)
		}
	}
}
