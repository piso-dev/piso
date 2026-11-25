package technocore

import (
	"encoding/json"
	"fmt"
	"net/http"
	"piso/gateway/internal/model"
	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

// SecretGroups exchanges an authoritative snapshot, never a local merge.
func SecretGroups(st *store.Store, dataDir string, body any) (string, error) {
	id, err := tc.Load(tc.Path(dataDir))
	if err != nil {
		return "", ErrUnpaired
	}
	method := http.MethodGet
	var raw []byte
	if body != nil {
		method = http.MethodPost
		raw, err = json.Marshal(body)
		if err != nil {
			return "", err
		}
	}
	code, result, err := Call(id, method, "/api/v1/secret-groups", nil, raw)
	if err != nil {
		return "", err
	}
	if code != 200 {
		return "", fmt.Errorf("secret groups coordinator HTTP %d: %s", code, result)
	}
	var out struct {
		Version        int                 `json:"version"`
		Groups         []model.SecretGroup `json:"groups"`
		CreatedGroupID string              `json:"createdGroupId"`
	}
	if err := json.Unmarshal(result, &out); err != nil {
		return "", err
	}
	if out.Version != 1 || out.Groups == nil {
		return "", fmt.Errorf("invalid secret groups snapshot")
	}
	if err := st.ApplySecretGroups(out.Groups); err != nil {
		return "", err
	}
	return out.CreatedGroupID, nil
}
