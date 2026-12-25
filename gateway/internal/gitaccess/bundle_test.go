package gitaccess

import (
	"encoding/json"
	"testing"
)

// The admin token travels in the sealed Git bundle so every enrolled gateway
// can run the admin-guarded operations. Bundles written before the field existed
// decode with it empty.
func TestBundleCarriesAdminTokenAndReadsLegacyBundles(t *testing.T) {
	cfg := Config{Provider: "gitea", BaseURL: "https://git.test"}
	plain, err := Encode(cfg, "user-token", "admin-token", []string{"demo"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if b.Token != "user-token" || b.AdminToken != "admin-token" || len(b.Workers) != 1 {
		t.Fatalf("bundle = %+v", b)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(plain), &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "adminToken")
	legacy, _ := json.Marshal(raw)
	b2, err := Decode(string(legacy))
	if err != nil || b2.Token != "user-token" || b2.AdminToken != "" {
		t.Fatalf("legacy decode = %+v, %v", b2, err)
	}
}
