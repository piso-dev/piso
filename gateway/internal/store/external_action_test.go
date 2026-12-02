package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestExpireExternalActions(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	st.state.ExternalActions = []ExternalActionRec{
		{ID: "coolify_old", Provider: ProviderCoolify, Action: ActionDeploy, Status: "deploying", StartedAt: now.Add(-2 * time.Hour), Revision: 1},
		{ID: "coolify_new", Provider: ProviderCoolify, Action: ActionDeploy, Status: "deploying", StartedAt: now, Revision: 1},
		// Restart is inline: no bound, so an old timestamp must not expire it.
		{ID: "coolify_restart", Provider: ProviderCoolify, Action: ActionRestart, Status: "restarting", StartedAt: now.Add(-2 * time.Hour), Revision: 1},
	}
	expired, err := st.ExpireExternalActions(now)
	if err != nil || expired != 1 {
		t.Fatalf("expired=%d err=%v", expired, err)
	}
	old, _ := st.ExternalAction("coolify_old")
	if old.Status != ActionStatusUnknown || old.Error == "" || old.Retryable {
		t.Fatalf("stuck deployment not marked unknown: %+v", old)
	}
	if recent, _ := st.ExternalAction("coolify_new"); recent.Status != "deploying" {
		t.Fatalf("a recent deployment was expired: %+v", recent)
	}
	if restart, _ := st.ExternalAction("coolify_restart"); restart.Status != "restarting" {
		t.Fatalf("an unbounded action was expired: %+v", restart)
	}
}
