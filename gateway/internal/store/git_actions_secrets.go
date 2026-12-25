package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/gitaccess"
)

// gitActionsSecretsTarget names the repository and the Actions secrets to
// write. A value is a $step: reference to an earlier step's public result, or a
// $input:/$secret: reference resolved at execute, so a plaintext secret never
// enters the plan record.
type gitActionsSecretsTarget struct {
	Repository string                 `json:"repository"`
	Secrets    []gitActionsSecretSpec `json:"secrets"`
}

type gitActionsSecretSpec struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
}

type gitActionsSecretsProvider struct{}

func (gitActionsSecretsProvider) Kind() string               { return ProviderGit }
func (gitActionsSecretsProvider) Action() string             { return ActionSetActionsSecrets }
func (gitActionsSecretsProvider) ConnectionKind() string     { return gitaccess.Kind }
func (gitActionsSecretsProvider) Inline() bool               { return true }
func (gitActionsSecretsProvider) InProgressStatus() string   { return "setting_secrets" }
func (gitActionsSecretsProvider) SuccessStatus() string      { return "secrets_set" }
func (gitActionsSecretsProvider) MaxDuration() time.Duration { return 0 }
func (gitActionsSecretsProvider) Automatic(SecretRec) bool   { return false }

// ValidateRawTarget refuses a plaintext value at proposal time, before any
// reference is resolved. The resolved target Validate sees at execute may
// legitimately hold the real value, so this check cannot live in Validate.
func (gitActionsSecretsProvider) ValidateRawTarget(target json.RawMessage) error {
	var t gitActionsSecretsTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid Actions secrets target")
	}
	for _, s := range t.Secrets {
		v := strings.TrimSpace(s.Value)
		// A reference is the whole point: $step: is an earlier step's public
		// result, and $input:/$secret: is a value supplied at execute. A
		// plaintext value is refused so a secret never enters the plan record.
		if v == "" || !isPlanReference(v) {
			return fmt.Errorf("secret %s must use a $step:, $input: or $secret: reference; a plaintext value is never stored in a plan", s.Name)
		}
	}
	return nil
}

func (gitActionsSecretsProvider) Validate(target json.RawMessage) error {
	var t gitActionsSecretsTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid Actions secrets target")
	}
	repo := strings.TrimSpace(t.Repository)
	if repo == "" {
		return fmt.Errorf("repository is required")
	}
	// At proposal the repository may be a reference; only a resolved value can
	// be shape-checked.
	if !isPlanReference(repo) {
		if _, _, ok := splitRepoPath(repo); !ok {
			return fmt.Errorf("repository must be one owner and one name")
		}
	}
	if len(t.Secrets) == 0 {
		return fmt.Errorf("at least one secret is required")
	}
	seen := map[string]bool{}
	for _, s := range t.Secrets {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			return fmt.Errorf("a secret needs a name")
		}
		if seen[name] {
			return fmt.Errorf("%s is declared more than once", name)
		}
		seen[name] = true
	}
	return nil
}

func (gitActionsSecretsProvider) Ready(secret SecretRec, _ ExternalActionRec, _ map[string]json.RawMessage) (bool, string) {
	return gitActionsReady(secret, true)
}

func (gitActionsSecretsProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != gitaccess.Kind || secret.Git == nil {
		return fmt.Errorf("Git connection is unavailable to this worker")
	}
	if !secret.Git.AllowActionsSecrets {
		return fmt.Errorf("this Git connection does not allow writing Actions secrets; enable it in the connection")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("this action requires a human approval")
	}
	return nil
}

func (gitActionsSecretsProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t gitActionsSecretsTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid Actions secrets target")
	}
	specs := make([]gitaccess.SecretSpec, 0, len(t.Secrets))
	names := make([]string, 0, len(t.Secrets))
	for _, s := range t.Secrets {
		specs = append(specs, gitaccess.SecretSpec{Name: s.Name, Value: s.Value})
		names = append(names, s.Name)
	}
	if err := gitaccess.SetActionsSecrets(ctx, client, *secret.Git, secret.GitToken(true), secret.ID, t.Repository, specs); err != nil {
		var se *gitaccess.SecretError
		if errors.As(err, &se) {
			return nil, &ActionError{Retryable: se.Retryable, Ambiguous: se.Ambiguous, Err: err}
		}
		return nil, err
	}
	return json.Marshal(map[string]any{"repository": t.Repository, "secrets": names})
}

func init() { registerActionProvider(gitActionsSecretsProvider{}) }

// gitActionsReady runs the connection checks a plan page needs before a human
// clicks Run. Revalidate repeats them at execution, but its error is only
// logged once the run is in flight, so the page would show a blocked plan with
// no reason. The same checks here put the reason on the step and disable Run.
func gitActionsReady(secret SecretRec, secrets bool) (bool, string) {
	if secret.Kind != gitaccess.Kind || secret.Git == nil {
		return false, "Git connection is unavailable to this worker"
	}
	if secrets && !secret.Git.AllowActionsSecrets {
		return false, "this Git connection does not allow writing Actions secrets; enable it in the connection"
	}
	if !secrets && !secret.Git.AllowActionsVariables {
		return false, "this Git connection does not allow writing Actions variables; enable it in the connection"
	}
	return true, ""
}

// isPlanReference reports whether a target string is a plan reference the
// executor substitutes, rather than a literal.
func isPlanReference(v string) bool {
	return strings.HasPrefix(v, "$step:") || strings.HasPrefix(v, "$input:") || strings.HasPrefix(v, "$secret:")
}

// splitRepoPath validates one owner and one repository component. It mirrors
// the gitaccess rule without exporting it.
func splitRepoPath(repo string) (string, string, bool) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
		return "", "", false
	}
	return parts[0], parts[1], true
}
