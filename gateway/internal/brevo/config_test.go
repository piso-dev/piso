package brevo

import (
	"testing"
)

func TestConfigNormalizeDefaultsHost(t *testing.T) {
	cfg, err := (Config{}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if cfg.APIHost != defaultAPIHost {
		t.Fatalf("want default host %q, got %q", defaultAPIHost, cfg.APIHost)
	}
	if cfg.AllowedHost() != "api.brevo.com" {
		t.Fatalf("want api.brevo.com, got %q", cfg.AllowedHost())
	}
}

func TestConfigNormalizeTrimsTrailingSlash(t *testing.T) {
	cfg, err := (Config{APIHost: "https://api.example.com/v3/"}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if cfg.Endpoint() != "https://api.example.com/v3" {
		t.Fatalf("unexpected endpoint %q", cfg.Endpoint())
	}
	if cfg.AllowedHost() != "api.example.com" {
		t.Fatalf("unexpected host %q", cfg.AllowedHost())
	}
}

func TestConfigNormalizeRejectsInsecureHost(t *testing.T) {
	if _, err := (Config{APIHost: "http://api.brevo.com/v3"}).Normalize(); err == nil {
		t.Fatal("want an error for an http host")
	}
	if _, err := (Config{APIHost: "https://user:pass@api.brevo.com"}).Normalize(); err == nil {
		t.Fatal("want an error for a host with userinfo")
	}
}

func TestConfigPermitsReadAlways(t *testing.T) {
	cfg, _ := (Config{}).Normalize()
	if !cfg.Permits(OpRead) {
		t.Fatal("read must always be permitted")
	}
	if cfg.Permits(OpDomainWrite) {
		t.Fatal("domain write must be denied without a grant")
	}
	granted, _ := (Config{Allow: []string{OpDomainWrite}}).Normalize()
	if !granted.Permits(OpDomainWrite) {
		t.Fatal("domain write must be permitted when granted")
	}
}

func TestConfigRejectsUnknownOperation(t *testing.T) {
	if _, err := (Config{Allow: []string{"launchMissiles"}}).Normalize(); err == nil {
		t.Fatal("want an error for an unknown operation")
	}
}

func TestBundleRoundTrip(t *testing.T) {
	cfg, _ := (Config{Allow: []string{OpDomainWrite}}).Normalize()
	plain, err := Encode(cfg, "xkeysib-secret", []string{"piso"})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	b, err := Decode(plain)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if b.APIKey != "xkeysib-secret" || len(b.Workers) != 1 || b.Workers[0] != "piso" {
		t.Fatalf("unexpected bundle: %+v", b)
	}
	if !b.Config.Permits(OpDomainWrite) {
		t.Fatal("grant was lost in the round trip")
	}
}

func TestDecodeRejectsEmptyKey(t *testing.T) {
	if _, err := Decode(`{"version":1,"config":{},"apiKey":""}`); err == nil {
		t.Fatal("want an error for a bundle without a key")
	}
}

func TestNormalizeDomain(t *testing.T) {
	got, err := NormalizeDomain("Example.COM.")
	if err != nil || got != "example.com" {
		t.Fatalf("want example.com, got %q (%v)", got, err)
	}
	for _, bad := range []string{"", "localhost", "has space.com", "http://example.com"} {
		if _, err := NormalizeDomain(bad); err == nil {
			t.Fatalf("want an error for %q", bad)
		}
	}
}

func TestRecordHost(t *testing.T) {
	cases := map[string]string{
		"mail._domainkey.": "mail._domainkey",
		"_dmarc":           "_dmarc",
		"":                 "@",
	}
	for in, want := range cases {
		if got := (DNSRecord{HostName: in}).Host(); got != want {
			t.Fatalf("Host(%q) = %q, want %q", in, got, want)
		}
	}
}
