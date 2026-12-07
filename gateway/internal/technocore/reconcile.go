package technocore

import (
	"errors"
	"log"
	"math/rand"
	"os"
	"sync"
	"time"

	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

const (
	reconcileInterval   = 45 * time.Second
	reconcileMinBackoff = time.Second
	reconcileMaxBackoff = 2 * time.Minute
)

// Reconciler pulls secret snapshots and republishes local secrets on a
// timer, and when the websocket nudges it. Pushes from the coordinator are
// hints: a gateway that was down misses them, and a sync that fails during
// ready is not retried by the socket loop. This loop is the retry.
//
// It is single-flight (one goroutine) and never runs HTTP on the websocket
// read loop. A failed attempt backs off from 1s to 2m with jitter. Nudges
// during that backoff are coalesced, not a tight loop.
type Reconciler struct {
	st      *store.Store
	dataDir string
	nudge   chan struct{}
}

func newReconciler(st *store.Store, dataDir string) *Reconciler {
	return &Reconciler{
		st:      st,
		dataDir: dataDir,
		nudge:   make(chan struct{}, 1),
	}
}

// Nudge asks for a reconcile soon. Non-blocking: a pending nudge is enough.
func (r *Reconciler) Nudge() {
	if r == nil {
		return
	}
	select {
	case r.nudge <- struct{}{}:
	default:
	}
}

// nudgeHook is the process-wide handle a dashboard handler uses to ask the
// reconcile loop for an immediate pass. It exists because the loop is started
// before the HTTP server is built and the Server has no other route to it. A
// nil hook (tests, or a gateway whose loop never started) makes Nudge a no-op,
// so a missing wire degrades to the 45 s timer rather than a panic.
var (
	nudgeMu   sync.Mutex
	nudgeHook func()
)

// SetNudgeHook installs the reconcile trigger. Called once by Run.
func SetNudgeHook(fn func()) {
	nudgeMu.Lock()
	defer nudgeMu.Unlock()
	nudgeHook = fn
}

// Nudge requests a reconcile pass now. Dashboard writes call it so an edit is
// published in seconds instead of at the next timer tick: with a 45 s interval,
// a topology edit could otherwise sit local long enough to look lost.
func Nudge() {
	nudgeMu.Lock()
	fn := nudgeHook
	nudgeMu.Unlock()
	if fn != nil {
		fn()
	}
}

// StartReconciler creates the reconcile loop, installs the process-wide nudge
// hook, and starts the loop. Call it before the HTTP servers so a dashboard
// write can never arrive before the hook is installed: a nudge with no hook is
// a safe no-op, and that window would silently delay the pass to the next tick.
func StartReconciler(st *store.Store, dataDir string) *Reconciler {
	rec := newReconciler(st, dataDir)
	SetNudgeHook(rec.Nudge)
	go rec.loop()
	return rec
}

func (r *Reconciler) loop() {
	backoff := reconcileMinBackoff
	next := time.Now()
	for {
		wait := time.Until(next)
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		// While a failure backoff is in force, ignore nudges. Selecting the
		// nudge channel here would spin if the socket kept signaling a down
		// coordinator. One coalesced nudge stays buffered for the next success.
		if backoff > reconcileMinBackoff && time.Now().Before(next) {
			<-timer.C
		} else {
			select {
			case <-r.nudge:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			case <-timer.C:
			}
		}
		if err := r.once(); err != nil {
			log.Printf("technocore: reconcile: %v", err)
			setLive(func(s *Status) { s.LastError = err.Error() })
			delay := jitterDuration(backoff)
			next = time.Now().Add(delay)
			backoff = growBackoff(backoff)
			continue
		}
		backoff = reconcileMinBackoff
		next = time.Now().Add(reconcileInterval)
	}
}

func (r *Reconciler) once() error {
	id, err := tc.Load(tc.Path(r.dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if id.Status != tc.StatusActive || id.ServerURL == "" {
		return nil
	}
	if err := r.st.ConfigureSecretSharing(id.PrincipalID, id.Name, nil); err != nil {
		return err
	}
	// Enrollment must retry even when unrelated secret/provider sync fails.
	localErr := syncLocalWorkers(r.st, id)
	healBundles(r.st)
	if err := syncSecrets(r.st, r.dataDir, id); err != nil {
		return err
	}
	if err := syncAssignedWorkers(r.st, id); err != nil {
		return err
	}
	// Group snapshot failure must not prevent independent private grants or
	// provider configuration from recovering. Retain the cached snapshot and
	// report the failure after attempting the remaining reconciliation steps.
	_, groupErr := SecretGroups(r.st, r.dataDir, nil)
	if err := publishAllSecrets(r.st, r.dataDir); err != nil {
		return err
	}
	if err := syncPiProvider(r.st, r.dataDir, id); err != nil {
		return err
	}
	return errors.Join(localErr, groupErr)
}

func growBackoff(current time.Duration) time.Duration {
	if current < reconcileMinBackoff {
		current = reconcileMinBackoff
	}
	next := current * 2
	if next > reconcileMaxBackoff || next < current {
		return reconcileMaxBackoff
	}
	return next
}

// jitterDuration returns d ± 20%. A zero duration stays zero.
func jitterDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	span := int64(d) / 5
	if span <= 0 {
		return d
	}
	delta := rand.Int63n(span*2+1) - span
	return d + time.Duration(delta)
}
