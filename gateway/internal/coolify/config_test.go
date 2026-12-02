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
