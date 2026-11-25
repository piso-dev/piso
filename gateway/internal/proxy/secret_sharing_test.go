package proxy

import (
	"net/http"
	"piso/gateway/internal/model"
	"piso/gateway/internal/store"
	"testing"
)

func TestSharedSecretSubstitutionStopsOnDisconnect(t *testing.T) {
	h, st := testHandler(t)
	if err := st.ConfigureSecretSharing("local", "Local", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWorker(store.WorkerRec{Name: "piso-worker-hammerspace", Slug: "hammerspace", PrincipalID:"worker-1", IPs: []string{"192.168.107.50"}}); err != nil {
		t.Fatal(err)
	}
	rec := store.SecretRec{ID: "s", TechnocoreID:"resource-1", EnvKey: "KEY", Placeholder: "piso_shared_test", Value: "private-credential", Workers: []string{"hammerspace@gateway:remote"}, AllowedHosts: []string{"api.example.test"}}
	if err := st.AddSecret(rec); err != nil {
		t.Fatal(err)
	}
	if err := st.SyncRulesForSecret(rec); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("GET", "https://api.example.test/path", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.RemoteAddr = "192.168.107.50:1000"
	req.Header.Set("Authorization", "Bearer "+rec.Placeholder)
	if d := h.decide(req, "https", nil); d.Action != model.ActionBlock {
		t.Fatal("unconfirmed foreign credential allowed", d)
	}
	if err := st.ApplySecretGroups([]model.SecretGroup{{ID:"g",Name:"hammerspace",SecretIDs:[]string{"resource-1"},Members:[]model.SecretGroupMember{{GatewayID:"local",WorkerID:"worker-1"}}}}); err != nil {
		t.Fatal(err)
	}
	if d := h.decide(req, "https", nil); d.Action != model.ActionSubstitute {
		t.Fatal("confirmed credential blocked", d)
	}
	if err := st.ApplySecretGroups([]model.SecretGroup{{ID:"g",Name:"hammerspace",SecretIDs:[]string{"resource-1"}}}); err != nil {
		t.Fatal(err)
	}
	if d := h.decide(req, "https", nil); d.Action != model.ActionBlock {
		t.Fatal("stale placeholder allowed after disconnect", d)
	}
}
