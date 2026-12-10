package server

import (
	"context"
	"log"
	"strings"
	"time"
)

// externalActionInterval is how often the executor looks for work. A tracked
// deployment is submitted promptly and then polled at this cadence.
const externalActionInterval = 15 * time.Second

// RunExternalActions is the gateway's external-mutation executor. It is the
// only caller of a tracked provider's Submit and Poll: workers propose, humans
// approve, and the gateway executes. It is started once per process beside the
// other background loops.
func (s *Server) RunExternalActions(ctx context.Context) {
	// Run once at startup: a restart resumes a submitted operation instead of
	// waiting a full interval.
	s.runExternalActionsOnce(ctx)
	ticker := time.NewTicker(externalActionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runExternalActionsOnce(ctx)
		}
	}
}

func (s *Server) runExternalActionsOnce(ctx context.Context) {
	if s.Store == nil {
		return
	}
	if expired, err := s.Store.ExpireExternalActions(time.Now().UTC()); err != nil {
		log.Printf("external actions: expire: %v", err)
	} else if expired > 0 {
		log.Printf("external actions: %d marked unknown after the provider bound", expired)
	}
	gatewayID := s.Store.GatewayID()
	for _, rec := range s.Store.ExternalActions() {
		if ctx.Err() != nil {
			return
		}
		if rec.OwnerGatewayID != "" && rec.OwnerGatewayID != gatewayID {
			continue
		}
		if _, err := s.advanceExternalAction(ctx, rec.ID); err != nil && !strings.Contains(err.Error(), "in progress") {
			log.Printf("external action %s: %v", rec.ID, err)
		}
	}
	// Plans are advanced after their steps, so a step approved by this pass is
	// submitted on the next tick rather than twice in one.
	s.runPlanPass(ctx)
}

func (s *Server) advanceExternalAction(ctx context.Context, id string) (bool, error) {
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return s.Store.AdvanceExternalAction(callCtx, s.httpClient(), id)
}
