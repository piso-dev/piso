package server

import (
	"testing"

	"piso/gateway/internal/cloudflare"
	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
)

// Every connection view and the generic secret summary must report only the
// presence of a stored value, never the value, so a dashboard can show Set
// versus Blank.
func TestViewsReportCredentialPresence(t *testing.T) {
	set := store.SecretRec{
		ID: "sec_set", Name: "set", Value: "secret-value",
		Cloudflare: &cloudflare.Config{},
		Git:        &gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"},
		AdminValue: "admin-value",
	}
	if !storeRecToSummary(set).ValueSet {
		t.Fatal("generic summary did not report valueSet")
	}
	if !cloudflareView(set).CredentialSet {
		t.Fatal("cloudflare view did not report credentialSet")
	}
	if v := gitView(set); !v.TokenSet || !v.AdminTokenSet {
		t.Fatalf("git view tokenSet=%v adminTokenSet=%v", v.TokenSet, v.AdminTokenSet)
	}

	blank := store.SecretRec{
		ID: "sec_blank", Name: "blank",
		Cloudflare: &cloudflare.Config{},
		Git:        &gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"},
	}
	if storeRecToSummary(blank).ValueSet {
		t.Fatal("blank summary reported valueSet")
	}
	if cloudflareView(blank).CredentialSet {
		t.Fatal("blank cloudflare view reported credentialSet")
	}
	if v := gitView(blank); v.TokenSet || v.AdminTokenSet {
		t.Fatalf("blank git view tokenSet=%v adminTokenSet=%v", v.TokenSet, v.AdminTokenSet)
	}
}
