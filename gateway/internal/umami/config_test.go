package umami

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
	if cfg.AllowedHost() != "api.umami.is" {
		t.Fatalf("want api.umami.is, got %q", cfg.AllowedHost())
	}
}

func TestConfigNormalizeTrimsTrailingSlash(t *testing.T) {
	cfg, err := (Config{APIHost: "https://analytics.example.com/api/"}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if cfg.Endpoint() != "https://analytics.example.com/api" {
		t.Fatalf("unexpected endpoint %q", cfg.Endpoint())
	}
	if cfg.AllowedHost() != "analytics.example.com" {
		t.Fatalf("unexpected host %q", cfg.AllowedHost())
	}
}

func TestConfigNormalizeRejectsInsecureHost(t *testing.T) {
	if _, err := (Config{APIHost: "http://analytics.example.com/api"}).Normalize(); err == nil {
		t.Fatal("want an error for an http host")
	}
	if _, err := (Config{APIHost: "https://user:pass@analytics.example.com/api"}).Normalize(); err == nil {
		t.Fatal("want an error for a host with userinfo")
	}
}

func TestConfigPermitsReadAlways(t *testing.T) {
	cfg, _ := (Config{}).Normalize()
	if !cfg.Permits(OpRead) {
		t.Fatal("read must always be permitted")
	}
	if cfg.Permits(OpWebsiteWrite) {
		t.Fatal("website write must be denied without a grant")
	}
	granted, _ := (Config{Allow: []string{OpWebsiteWrite}}).Normalize()
	if !granted.Permits(OpWebsiteWrite) {
		t.Fatal("website write must be permitted when granted")
	}
}

func TestConfigNormalizeRejectsUnknownOperation(t *testing.T) {
	if _, err := (Config{Allow: []string{"websiteWrite", "nope"}}).Normalize(); err == nil {
		t.Fatal("want an error for an unknown operation")
	}
}

func TestNormalizeID(t *testing.T) {
	id, err := NormalizeID("  AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE ")
	if err != nil {
		t.Fatalf("NormalizeID: %v", err)
	}
	if id != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
		t.Fatalf("unexpected id %q", id)
	}
	if _, err := NormalizeID("not-a-uuid"); err == nil {
		t.Fatal("want an error for a non-UUID")
	}
	if _, err := NormalizeID(""); err == nil {
		t.Fatal("want an error for an empty id")
	}
}

func TestNormalizeDomain(t *testing.T) {
	domain, err := NormalizeDomain(" Example.COM. ")
	if err != nil {
		t.Fatalf("NormalizeDomain: %v", err)
	}
	if domain != "example.com" {
		t.Fatalf("unexpected domain %q", domain)
	}
	if _, err := NormalizeDomain("not a domain"); err == nil {
		t.Fatal("want an error for a non-domain")
	}
}

func TestBundleRoundTrip(t *testing.T) {
	cfg, _ := (Config{APIHost: "https://analytics.example.com/api", Allow: []string{OpWebsiteWrite}}).Normalize()
	plain, err := Encode(cfg, "umami_key", []string{"worker-a"})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	b, err := Decode(plain)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if b.APIKey != "umami_key" || b.Config.APIHost != cfg.APIHost || len(b.Workers) != 1 || b.Workers[0] != "worker-a" {
		t.Fatalf("unexpected bundle: %+v", b)
	}
	if _, err := Decode(`{"version":2,"apiKey":"x"}`); err == nil {
		t.Fatal("want an error for an unknown version")
	}
}
