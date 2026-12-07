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
			{UUID: "srv-1", Roles: []RoleConfig{{Name: "database", Description: " primary DB "}, {Name: "database", Description: "dup"}, {Name: " "}}, IPEnv: " SERVER_1_IP "},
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
	if !ok || len(s.Roles) != 1 || s.Roles[0].Name != "database" || s.Roles[0].Description != "primary DB" || s.IPEnv != "SERVER_1_IP" {
		t.Fatalf("unexpected srv-1 %+v (ok=%v)", s, ok)
	}
}

func TestBundleCarriesTopology(t *testing.T) {
	cfg, err := (Config{
		BaseURL: "https://coolify.example.com",
		Servers: []ServerConfig{{UUID: "srv-1", Roles: []RoleConfig{{Name: "database", Description: "primary"}}, IPEnv: "SERVER_1_IP"}},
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
	if len(b.Config.Servers) != 1 || b.Config.Servers[0].IPEnv != "SERVER_1_IP" || b.Config.Servers[0].Roles[0].Description != "primary" {
		t.Fatalf("topology did not survive the bundle: %+v", b.Config)
	}
}
