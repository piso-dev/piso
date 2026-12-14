package store

import (
	"errors"
	"testing"
	"time"
)

const nudgeWorker = "piso-worker-ship"

func enqueue(t *testing.T, st *Store, key, session string) Nudge {
	t.Helper()
	n, created, err := st.EnqueueNudge(Nudge{
		Key: key, Worker: nudgeWorker, Session: session,
		Channel: "telegram", Kind: "prompt", Text: "continue",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatalf("%s was not created", key)
	}
	return n
}

func TestNudgeLifecycle(t *testing.T) {
	st := testStore(t)
	now := time.Now()
	enq := enqueue(t, st, "plan:p1:complete", "tg-9")
	if enq.ID == "" || enq.State != MailPending || enq.Kind != "prompt" {
		t.Fatalf("enqueued %+v", enq)
	}
	if !st.PendingNudges(nudgeWorker) {
		t.Fatal("a pending nudge must report as pending")
	}
	taken := st.TakeNudges(nudgeWorker, nil, now, 20)
	if len(taken) != 1 || taken[0].ID != enq.ID || taken[0].State != MailDelivered {
		t.Fatalf("taken %+v", taken)
	}
	// A hand-out is not a removal.
	if len(st.Nudges(nudgeWorker)) != 1 {
		t.Fatalf("queue %+v", st.Nudges(nudgeWorker))
	}
	if again := st.TakeNudges(nudgeWorker, nil, now, 20); len(again) != 0 {
		t.Fatalf("redelivered too early: %+v", again)
	}
	if err := st.AckNudges([]string{enq.ID}); err != nil {
		t.Fatal(err)
	}
	if len(st.Nudges(nudgeWorker)) != 0 || st.PendingNudges(nudgeWorker) {
		t.Fatalf("queue not empty: %+v", st.Nudges(nudgeWorker))
	}
	if err := st.AckNudges([]string{"nope"}); err != nil {
		t.Fatal(err)
	}
}

// The key is what lets a reconciling caller enqueue on every pass without
// waking the agent twice.
func TestNudgeKeyIsIdempotent(t *testing.T) {
	st := testStore(t)
	first := enqueue(t, st, "plan:p1:complete", "tg-9")
	again, created, err := st.EnqueueNudge(Nudge{
		Key: "plan:p1:complete", Worker: nudgeWorker, Session: "tg-9",
		Channel: "telegram", Text: "a second wake",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("the same key must not create a second delivery")
	}
	if again.ID != first.ID || again.Text != "continue" {
		t.Fatalf("repeat returned %+v, want the original %s", again, first.ID)
	}
	if len(st.Nudges(nudgeWorker)) != 1 {
		t.Fatalf("queue %+v", st.Nudges(nudgeWorker))
	}
	// A different worker may use the same key: the key is per worker.
	if _, _, err := st.EnqueueNudge(Nudge{
		Key: "plan:p1:complete", Worker: "piso-worker-other", Session: "tg-9",
		Channel: "telegram", Text: "other",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNudgeRequiresAKey(t *testing.T) {
	st := testStore(t)
	_, _, err := st.EnqueueNudge(Nudge{Worker: nudgeWorker, Session: "tg-9", Text: "x"})
	if err == nil {
		t.Fatal("an empty key must be refused: every delivery needs dedupe")
	}
}

func TestNudgeRedeliversAfterVisibility(t *testing.T) {
	st := testStore(t)
	now := time.Now()
	enq := enqueue(t, st, "k1", "tg-9")
	if got := st.TakeNudges(nudgeWorker, nil, now, 20); len(got) != 1 {
		t.Fatalf("first take %+v", got)
	}
	late := st.TakeNudges(nudgeWorker, nil, now.Add(MailVisibility), 20)
	if len(late) != 1 || late[0].ID != enq.ID {
		t.Fatalf("expected a redelivery, got %+v", late)
	}
	if late[0].Attempts != 1 {
		t.Fatalf("attempts %d", late[0].Attempts)
	}
}

// A worker with one process per channel takes only its own stream, so a
// Telegram poll is never handed a White Noise session.
func TestNudgeChannelFilter(t *testing.T) {
	st := testStore(t)
	now := time.Now()
	enqueue(t, st, "tg", "tg-9")
	if _, _, err := st.EnqueueNudge(Nudge{
		Key: "wn", Worker: nudgeWorker, Session: "wn-abc",
		Channel: "whitenoise", Text: "continue",
	}); err != nil {
		t.Fatal(err)
	}
	got := st.TakeNudges(nudgeWorker, []string{"whitenoise"}, now, 20)
	if len(got) != 1 || got[0].Session != "wn-abc" {
		t.Fatalf("whitenoise take %+v", got)
	}
	// The Telegram nudge is still pending, untouched by the other channel.
	left := st.Nudges(nudgeWorker)
	if len(left) != 2 {
		t.Fatalf("queue %+v", left)
	}
	for _, n := range left {
		if n.Session == "tg-9" && n.State != MailPending {
			t.Fatalf("telegram nudge was taken by the wrong channel: %+v", n)
		}
	}
	// `ctl` rides with the Telegram process.
	if _, _, err := st.EnqueueNudge(Nudge{
		Key: "ctl", Worker: nudgeWorker, Session: "ctl-op",
		Channel: "ctl", Text: "continue",
	}); err != nil {
		t.Fatal(err)
	}
	got = st.TakeNudges(nudgeWorker, []string{"telegram", "ctl"}, now, 20)
	if len(got) != 2 {
		t.Fatalf("telegram take %+v", got)
	}
}

// Overflow is refused, not dropped: a dropped nudge is a lost continuation.
func TestNudgeQueueIsBoundedAndRefuses(t *testing.T) {
	st := testStore(t)
	for i := 0; i < nudgeCap; i++ {
		enqueue(t, st, "k"+string(rune('a'+i%26))+string(rune('a'+i/26)), "tg-1")
	}
	_, _, err := st.EnqueueNudge(Nudge{
		Key: "overflow", Worker: nudgeWorker, Session: "tg-1", Channel: "telegram", Text: "x",
	})
	if !errors.Is(err, ErrNudgeQueueFull) {
		t.Fatalf("want ErrNudgeQueueFull, got %v", err)
	}
}

func TestNudgeTextIsCapped(t *testing.T) {
	st := testStore(t)
	long := make([]byte, NudgeTextMax+100)
	for i := range long {
		long[i] = 'x'
	}
	n, created, err := st.EnqueueNudge(Nudge{
		Key: "long", Worker: nudgeWorker, Session: "tg-1", Channel: "telegram", Text: string(long),
	})
	if err != nil || !created {
		t.Fatalf("enqueue %v %v", created, err)
	}
	if len(n.Text) != NudgeTextMax {
		t.Fatalf("text length %d", len(n.Text))
	}
}
