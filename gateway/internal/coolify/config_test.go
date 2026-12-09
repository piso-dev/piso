package coolify

import "testing"

func TestBundleRoundTrip(t *testing.T) {
	cfg, err := (Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Encode(cfg, "tok", []string{"alpha", "beta"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if b.Token != "tok" || b.Config.BaseURL != "https://coolify.example.com" || len(b.Workers) != 2 {
		t.Fatalf("unexpected bundle: %+v", b)
	}
	for _, bad := range []string{"", "{}", `{"version":1,"token":""}`, `{"version":2,"token":"x"}`, `{"version":1,"token":"x","config":{"baseURL":"http://insecure"}}`} {
		if _, err := Decode(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestTopologyNormalizes(t *testing.T) {
	cfg, err := (Config{
		BaseURL: "https://coolify.example.com",
		Servers: []ServerConfig{
			{UUID: "srv-1", Roles: []RoleConfig{{Name: "database", Description: " primary DB "}, {Name: "database", Description: "dup"}, {Name: " "}}},
			{UUID: "srv-1", Roles: []RoleConfig{{Name: "app"}}},
			{UUID: "  ", Roles: []RoleConfig{{Name: "app"}}},
			{UUID: "srv-2"},
		},
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers) != 2 {
		t.Fatalf("expected two servers, got %+v", cfg.Servers)
	}
	s, ok := cfg.ServerTopology("srv-1")
	if !ok || len(s.Roles) != 1 || s.Roles[0].Name != "database" || s.Roles[0].Description != "primary DB" {
		t.Fatalf("unexpected srv-1 %+v (ok=%v)", s, ok)
	}
}

func TestBundleCarriesTopology(t *testing.T) {
	cfg, err := (Config{
		BaseURL: "https://coolify.example.com",
		Servers: []ServerConfig{{UUID: "srv-1", Roles: []RoleConfig{{Name: "database", Description: "primary"}}}},
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Encode(cfg, "tok", []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Config.Servers) != 1 || b.Config.Servers[0].Roles[0].Name != "database" || b.Config.Servers[0].Roles[0].Description != "primary" {
		t.Fatalf("topology did not survive the bundle: %+v", b.Config)
	}
}

// An older bundle that still carries the removed ipEnv and ipValueRev keys must
// keep decoding: the sealed bundle is read with json.Unmarshal, which ignores
// unknown fields, so dropping the fields is backward compatible.
func TestDecodeDropsRemovedTopologyFields(t *testing.T) {
	plain := `{"version":1,"token":"tok","config":{"baseURL":"https://coolify.example.com","servers":[{"uuid":"srv-1","ipEnv":"SERVER_1_IP","ipValueRev":"rev1"}]}}`
	b, err := Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Config.Servers) != 1 || b.Config.Servers[0].UUID != "srv-1" {
		t.Fatalf("an old bundle did not decode: %+v", b.Config.Servers)
	}
}
