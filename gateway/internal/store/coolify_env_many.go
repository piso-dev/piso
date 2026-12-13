package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
)

// set_env_many writes one declaration set to several applications in one step.
// It is the fan-out case: a plan creates N compose applications and then sets
// the same variables on all of them. Each value may be a literal, a human
// value resolved from $input:, or a connection secret resolved from $secret:;
// the runner substitutes those before execute, so the value never enters the
// step record.
type coolifyEnvManyTarget struct {
	Applications []string              `json:"applications"`
	Envs         []coolifyEnvManyEntry `json:"envs"`
	IsPreview    bool                  `json:"isPreview,omitempty"`
}

type coolifyEnvManyEntry struct {
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
}

type coolifyEnvManyProvider struct{}

func (coolifyEnvManyProvider) Kind() string               { return ProviderCoolify }
func (coolifyEnvManyProvider) Action() string             { return ActionSetEnvMany }
func (coolifyEnvManyProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyEnvManyProvider) Inline() bool               { return true }
func (coolifyEnvManyProvider) InProgressStatus() string   { return "setting" }
func (coolifyEnvManyProvider) SuccessStatus() string      { return "env_set" }
func (coolifyEnvManyProvider) MaxDuration() time.Duration { return 0 }
func (coolifyEnvManyProvider) Automatic(SecretRec) bool   { return false }

func (coolifyEnvManyProvider) Validate(target json.RawMessage) error {
	var t coolifyEnvManyTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid environment target")
	}
	if len(t.Applications) == 0 {
		return fmt.Errorf("at least one application is required")
	}
	for _, app := range t.Applications {
		if strings.TrimSpace(app) == "" {
			return fmt.Errorf("an application reference is empty")
		}
	}
	if len(t.Envs) == 0 {
		return fmt.Errorf("at least one environment variable is required")
	}
	seen := map[string]bool{}
	for _, e := range t.Envs {
		key := strings.TrimSpace(e.Key)
		if key == "" {
			return fmt.Errorf("an environment variable needs a key")
		}
		if seen[key] {
			return fmt.Errorf("%s is declared more than once", key)
		}
		seen[key] = true
	}
	return nil
}

func (coolifyEnvManyProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (coolifyEnvManyProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyEnvManyTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid environment target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	vars := make([]coolify.EnvVar, 0, len(t.Envs))
	keys := make([]string, 0, len(t.Envs))
	for _, e := range t.Envs {
		vars = append(vars, coolify.EnvVar{Key: e.Key, Value: e.Value})
		keys = append(keys, e.Key)
	}
	// SetEnvs is an idempotent upsert, so a retry after a partial failure
	// re-applies the applications that already landed and writes the rest.
	for _, app := range t.Applications {
		if err := coolify.SetEnvs(ctx, client, cfg, secret.Value, app, vars, t.IsPreview); err != nil {
			return nil, err
		}
	}
	return json.Marshal(map[string]any{"applications": t.Applications, "keys": keys})
}

func init() { registerActionProvider(coolifyEnvManyProvider{}) }
