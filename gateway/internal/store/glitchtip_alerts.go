package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/glitchtip"
	"piso/gateway/internal/observability"
)

// glitchtip/set_alert upserts one project alert rule by name: create it when
// absent, replace it when present. The target is the desired state, so a
// re-run converges instead of adding a duplicate rule.
//
// A recipient secret (for example a Zulip API key) must be a $input: or
// $secret: reference, so it never enters the plan record.

type glitchtipAlertTarget struct {
	Org     string `json:"org,omitempty"`
	Project string `json:"project"`
	// Name is the reconcile key.
	Name string `json:"name"`
	// AlertID optionally names the rule to update by id instead of by name.
	AlertID *int `json:"alertId,omitempty"`
	// Threshold: alert when Quantity events occur within TimespanMinutes.
	TimespanMinutes *int `json:"timespanMinutes,omitempty"`
	Quantity        *int `json:"quantity,omitempty"`
	// Uptime alerts on any uptime monitor check failure.
	Uptime       *bool    `json:"uptime,omitempty"`
	Environments []string `json:"environments,omitempty"`
	// AlertRecipients are pass-through GlitchTip recipient objects, each with
	// a recipientType (email, webhook, slack, zulip, ...).
	AlertRecipients []map[string]any `json:"alertRecipients,omitempty"`
}

type glitchtipSetAlertProvider struct{ glitchtipConnection }

func (glitchtipSetAlertProvider) Kind() string               { return ProviderGlitchTip }
func (glitchtipSetAlertProvider) Action() string             { return ActionSetAlert }
func (glitchtipSetAlertProvider) ConnectionKind() string     { return observability.Kind }
func (glitchtipSetAlertProvider) Inline() bool               { return true }
func (glitchtipSetAlertProvider) InProgressStatus() string   { return "setting_alert" }
func (glitchtipSetAlertProvider) SuccessStatus() string      { return "alert_set" }
func (glitchtipSetAlertProvider) MaxDuration() time.Duration { return 0 }
func (glitchtipSetAlertProvider) Automatic(SecretRec) bool   { return false }

func (glitchtipSetAlertProvider) Validate(target json.RawMessage) error {
	var t glitchtipAlertTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid GlitchTip alert target")
	}
	if strings.TrimSpace(t.Project) == "" {
		return fmt.Errorf("project is required")
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("a rule name is required")
	}
	if t.TimespanMinutes != nil && *t.TimespanMinutes < 0 {
		return fmt.Errorf("timespanMinutes must not be negative")
	}
	if t.Quantity != nil && *t.Quantity < 0 {
		return fmt.Errorf("quantity must not be negative")
	}
	for i, r := range t.AlertRecipients {
		rt, _ := r["recipientType"].(string)
		if strings.TrimSpace(rt) == "" {
			return fmt.Errorf("alertRecipients[%d] needs a recipientType", i)
		}
	}
	return nil
}

func (glitchtipSetAlertProvider) Ready(secret SecretRec, rec ExternalActionRec, _ map[string]json.RawMessage) (bool, string) {
	return glitchtipConnectionReady(secret)
}

func (glitchtipSetAlertProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if ok, reason := glitchtipConnectionReady(secret); !ok {
		return fmt.Errorf("%s", reason)
	}
	return nil
}

func (glitchtipSetAlertProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t glitchtipAlertTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid GlitchTip alert target")
	}
	g, org, err := glitchtipContext(client, secret, t.Org)
	if err != nil {
		return nil, err
	}
	project := strings.TrimSpace(t.Project)
	name := strings.TrimSpace(t.Name)

	body := map[string]any{"name": name}
	if t.TimespanMinutes != nil {
		body["timespanMinutes"] = *t.TimespanMinutes
	}
	if t.Quantity != nil {
		body["quantity"] = *t.Quantity
	}
	if t.Uptime != nil {
		body["uptime"] = *t.Uptime
	}
	if t.Environments != nil {
		body["environments"] = t.Environments
	}
	if t.AlertRecipients != nil {
		body["alertRecipients"] = t.AlertRecipients
	}

	alerts, err := g.Alerts(ctx, org, project)
	if err != nil {
		return nil, glitchtipActionError(err)
	}
	var existing *glitchtip.Alert
	if t.AlertID != nil {
		for i := range alerts {
			if alerts[i].ID != nil && *alerts[i].ID == *t.AlertID {
				existing = &alerts[i]
				break
			}
		}
	} else {
		for i := range alerts {
			if strings.EqualFold(strings.TrimSpace(alerts[i].Name), name) {
				existing = &alerts[i]
				break
			}
		}
	}

	if existing != nil && existing.ID != nil {
		a, err := g.UpdateAlert(ctx, org, project, *existing.ID, body)
		if err != nil {
			return nil, glitchtipActionError(err)
		}
		return json.Marshal(map[string]any{"id": a.ID, "name": firstNonEmpty(a.Name, name), "created": false})
	}
	a, err := g.CreateAlert(ctx, org, project, body)
	if err != nil {
		return nil, glitchtipActionError(err)
	}
	return json.Marshal(map[string]any{"id": a.ID, "name": firstNonEmpty(a.Name, name), "created": true})
}

func init() { registerActionProvider(glitchtipSetAlertProvider{}) }
