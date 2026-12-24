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

// gitActionsVariablesTarget names a repository and the plaintext Actions
// variables to write. Variables are not secrets, so a literal value is allowed;
// a $step:/$input:/$secret: reference also resolves at execute time.

type gitActionsVariablesTarget struct {
	Repository string                   `json:"repository"`
	Variables  []gitActionsVariableSpec `json:"variables"`
}

type gitActionsVariableSpec struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
}

type gitActionsVariablesProvider struct{}

func (gitActionsVariablesProvider) Kind() string               { return ProviderGit }
func (gitActionsVariablesProvider) Action() string             { return ActionSetActionsVariables }
func (gitActionsVariablesProvider) ConnectionKind() string     { return gitaccess.Kind }
func (gitActionsVariablesProvider) Inline() bool               { return true }
func (gitActionsVariablesProvider) InProgressStatus() string   { return "setting_variables" }
func (gitActionsVariablesProvider) SuccessStatus() string      { return "variables_set" }
func (gitActionsVariablesProvider) MaxDuration() time.Duration { return 0 }
func (gitActionsVariablesProvider) Automatic(SecretRec) bool   { return false }

func (gitActionsVariablesProvider) Validate(target json.RawMessage) error {
	var t gitActionsVariablesTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid Actions variables target")
	}
	repo := strings.TrimSpace(t.Repository)
	if repo == "" {
		return fmt.Errorf("repository is required")
	}
	if !isPlanReference(repo) {
		if _, _, ok := splitRepoPath(repo); !ok {
			return fmt.Errorf("repository must be one owner and one name")
		}
	}
	if len(t.Variables) == 0 {
		return fmt.Errorf("at least one variable is required")
	}
	seen := map[string]bool{}
	for _, v := range t.Variables {
		name := strings.TrimSpace(v.Name)
		if name == "" {
			return fmt.Errorf("a variable needs a name")
		}
		if seen[name] {
			return fmt.Errorf("%s is declared more than once", name)
		}
		seen[name] = true
	}
	return nil
}

func (gitActionsVariablesProvider) Ready(secret SecretRec, _ ExternalActionRec, _ map[string]json.RawMessage) (bool, string) {
	return gitActionsReady(secret, false)
}

func (gitActionsVariablesProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != gitaccess.Kind || secret.Git == nil {
		return fmt.Errorf("Git connection is unavailable to this worker")
	}
	if !secret.Git.AllowActionsVariables {
		return fmt.Errorf("this Git connection does not allow writing Actions variables; enable it in the connection")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("this action requires a human approval")
	}
	return nil
}

func (gitActionsVariablesProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t gitActionsVariablesTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid Actions variables target")
	}
	specs := make([]gitaccess.VariableSpec, 0, len(t.Variables))
	names := make([]string, 0, len(t.Variables))
	for _, v := range t.Variables {
		specs = append(specs, gitaccess.VariableSpec{Name: v.Name, Value: v.Value})
		names = append(names, v.Name)
	}
	if err := gitaccess.SetActionsVariables(ctx, client, *secret.Git, secret.GitToken(true), secret.ID, t.Repository, specs); err != nil {
		var ve *gitaccess.VariableError
		if errors.As(err, &ve) {
			return nil, &ActionError{Retryable: ve.Retryable, Ambiguous: ve.Ambiguous, Err: err}
		}
		return nil, err
	}
	return json.Marshal(map[string]any{"repository": t.Repository, "variables": names})
}

func init() { registerActionProvider(gitActionsVariablesProvider{}) }
