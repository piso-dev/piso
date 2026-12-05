package observability

import "testing"

func bundleTestConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := (Config{
		Provider:          ProviderGrafana,
		BaseURL:           "https://grafana.example.test",
		MetricsDatasource: "metrics-uid",
		LogsDatasource:    "logs-uid",
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A connection must carry its provider, origin and pinned datasource uids with
// the credential, or a peer holds an inert token it cannot route.
func TestBundleRoundTripCarriesConfig(t *testing.T) {
	cfg := bundleTestConfig(t)
	plain, err := Encode(cfg, "tok", []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if b.Token != "tok" {
		t.Fatalf("token = %q", b.Token)
	}
	if b.Config.Provider != ProviderGrafana || b.Config.BaseURL != "https://grafana.example.test" {
		t.Fatalf("config = %+v", b.Config)
	}
	if b.Config.MetricsDatasource != "metrics-uid" || b.Config.LogsDatasource != "logs-uid" {
		t.Fatalf("datasources did not travel: %+v", b.Config)
	}
	if len(b.Workers) != 1 || b.Workers[0] != "alpha" {
		t.Fatalf("workers = %v", b.Workers)
	}
}

// AuthNone is a real topology: the config alone must round-trip with no token.
func TestBundleAllowsAuthNoneWithoutToken(t *testing.T) {
	cfg, err := (Config{Provider: ProviderGlitchTip, BaseURL: "https://errors.example.test", Auth: AuthNone}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Encode(cfg, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if b.Token != "" || b.Config.Auth != AuthNone {
		t.Fatalf("auth-none bundle = %+v", b)
	}
}

func TestBundleRejectsMalformedInput(t *testing.T) {
	cases := map[string]string{
		"not json":         "raw-token",
		"wrong version":    `{"version":2,"config":{"provider":"grafana","baseURL":"https://g.test"},"token":"t"}`,
		"missing token":    `{"version":1,"config":{"provider":"grafana","baseURL":"https://g.test"},"token":""}`,
		"unknown provider": `{"version":1,"config":{"provider":"nope","baseURL":"https://g.test"},"token":"t"}`,
		"missing base url": `{"version":1,"config":{"provider":"grafana"},"token":"t"}`,
	}
	for name, in := range cases {
		if _, err := Decode(in); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}
