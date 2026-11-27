package policy

import (
 "testing"
 "piso/gateway/internal/model"
)

func TestSecretGroupAccess(t *testing.T){
 sec:=model.Secret{ID:"s",Placeholder:"piso_group",Value:"v",GroupID:"g"}
 for _,group:=range []string{"","other","g"}{
  in:=Input{Worker:"hammerspace",SecretGroupID:group,SecretByPlaceholder:map[string]model.Secret{sec.Placeholder:sec}}
  if got:=in.secretAllowedForWorker(sec.Placeholder);got!=(group=="g"){t.Fatalf("group %q allowed=%v",group,got)}
 }
 sec.ScopeUnresolved=true
 in:=Input{SecretGroupID:"g",SecretByPlaceholder:map[string]model.Secret{sec.Placeholder:sec}}
 if in.secretAllowedForWorker(sec.Placeholder){t.Fatal("unresolved scope bypassed")}
}

// An application sidecar shares its project worker's direct grant and group.
func TestApplicationSharesWorkerScope(t *testing.T) {
	granted := model.Secret{ID: "s", Placeholder: "piso_x", Value: "v", Workers: []string{"news"}}
	in := Input{Worker: "news-app", Workers: []string{"news-app", "news"}, SecretByPlaceholder: map[string]model.Secret{"piso_x": granted}}
	if !in.secretAllowedForWorker("piso_x") {
		t.Fatal("app should share the worker's direct grant")
	}
	grouped := model.Secret{ID: "g", Placeholder: "piso_g", Value: "v", GroupID: "grp"}
	inGroup := Input{Worker: "news-app", Workers: []string{"news-app", "news"}, SecretGroupIDs: []string{"grp"}, SecretByPlaceholder: map[string]model.Secret{"piso_g": grouped}}
	if !inGroup.secretAllowedForWorker("piso_g") {
		t.Fatal("app should share the worker's group")
	}
}

