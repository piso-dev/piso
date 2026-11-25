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
