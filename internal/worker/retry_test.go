package worker

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/mail"
	"github.com/TurtleByte-IN/mailrules/internal/mail/mailtest"
	"github.com/TurtleByte-IN/mailrules/internal/message"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// recording notes the order emails are fetched in, holds the first until released, and says
// when new mail has been queued.
type recording struct {
	*mailtest.Mailbox
	started, release, queued chan struct{}
	once                     sync.Once
	mu                       sync.Mutex
	uids                     []uint32
}

func (r *recording) Watch(ctx context.Context, name string, lastUID uint32, out chan<- mail.NewMail) error {
	found, done := make(chan mail.NewMail), make(chan error, 1)
	go func() { done <- r.Mailbox.Watch(ctx, name, lastUID, found) }()
	for {
		select {
		case nm := <-found:
			out <- nm // QueueSize is more than this test delivers
			r.queued <- struct{}{}
		case err := <-done:
			return err
		}
	}
}

func (r *recording) Fetch(ctx context.Context, ref mail.MsgRef, maxBody int) (*message.Raw, error) {
	r.mu.Lock()
	r.uids = append(r.uids, ref.UID)
	r.mu.Unlock()
	r.once.Do(func() { close(r.started); <-r.release })
	return r.Mailbox.Fetch(ctx, ref, maxBody)
}

func (r *recording) fetched() []uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]uint32(nil), r.uids...)
}

// failed delivers an email that already failed and is due for the retry job.
func (e *env) failed(t *testing.T, subject string) mail.MsgRef {
	t.Helper()
	ref := e.mb.Deliver("INBOX", eml(subject))
	e.fail(t, ref)
	return ref
}

// fail records that an email failed and is due for the retry job.
func (e *env) fail(t *testing.T, ref mail.MsgRef) {
	t.Helper()
	m, _, err := e.st.IngestMessage(t.Context(), ref, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetMessageState(t.Context(), m.ID, store.StateError, 0, 1); err != nil {
		t.Fatal(err)
	}
}

func (e *env) goesLive(t *testing.T) {
	t.Helper()
	eventually(t, "status live", func() bool {
		a, _ := e.st.Account(t.Context(), e.sup.Account.ID)
		return a.Status == StatusLive && e.sup.Mailbox() != nil
	})
}

// The retry job takes one email at a time: mail that arrives while many are due, and an undo
// that waits for the processor, get their turn before the last of them.
func TestRetriesLetOthersIn(t *testing.T) {
	const backlog = 30 // with the new one, within one page of activity, which state reads
	e := newEnv(t)
	e.sup.RetryEvery = time.Hour
	mb := &recording{Mailbox: e.mb, started: make(chan struct{}), release: make(chan struct{}), queued: make(chan struct{}, 1)}
	e.sup.Open = func(context.Context) (mail.Mailbox, error) { return mb, nil }
	var last mail.MsgRef
	for i := range backlog {
		last = e.failed(t, fmt.Sprintf("failed %d", i))
	}
	stop := e.run(t)
	defer stop()
	e.goesLive(t)
	e.sup.Wake()
	<-mb.started // the first retry is running
	fresh := e.mb.Deliver("INBOX", eml("new"))
	<-mb.queued
	undo := make(chan int, 1)
	go func() {
		_ = e.sup.locked(func() error { undo <- len(mb.fetched()); return nil })
	}()
	time.Sleep(50 * time.Millisecond) // the undo waits
	close(mb.release)
	eventuallyWithin(t, time.Minute, "everything to be processed", func() bool {
		return e.state(t, last) == store.StateActed && e.state(t, fresh) == store.StateActed
	})
	order := mb.fetched()
	if len(order) != backlog+1 || order[len(order)-1] == fresh.UID {
		t.Errorf("%d emails fetched, the new one (uid %d) last: %v", len(order), fresh.UID, order)
	}
	if n := <-undo; n >= backlog {
		t.Errorf("the undo had its turn only after %d emails", n)
	}
}

// Wake runs the retry job without waiting for its next turn; asked before the mailbox is
// connected, it runs once it is.
func TestWakeRunsTheRetryJobNow(t *testing.T) {
	e := newEnv(t)
	e.sup.RetryEvery = time.Hour
	before := e.failed(t, "asked while offline")
	after := e.mb.Deliver("INBOX", eml("asked while live")) // there before the watch starts, so not new mail
	e.sup.Wake()
	e.sup.Wake() // asking twice does not block
	stop := e.run(t)
	eventually(t, "the email due before the start", func() bool { return e.state(t, before) == store.StateActed })
	// The job looks once more before it rests; a new supervisor, never woken, is at rest.
	stop()
	stop = e.run(t)
	defer stop()
	e.goesLive(t)

	e.fail(t, after)
	time.Sleep(50 * time.Millisecond)
	if got := e.state(t, after); got != store.StateError {
		t.Fatalf("retried before it was asked for: %s", got)
	}
	e.sup.Wake()
	eventually(t, "the email due after the start", func() bool { return e.state(t, after) == store.StateActed })
}

// The manager wakes the account asked for; one that is not running is no error.
func TestManagerWake(t *testing.T) {
	e := newEnv(t)
	e.sup.RetryEvery = time.Hour
	ref := e.failed(t, "due")
	m := &Manager{}
	ctx, cancel := context.WithCancel(t.Context())
	m.Start(ctx, e.sup)
	defer func() { cancel(); m.Wait() }()
	e.goesLive(t)
	m.Wake(e.sup.Account.ID + 1)
	time.Sleep(50 * time.Millisecond)
	if got := e.state(t, ref); got != store.StateError {
		t.Fatalf("another account's wake retried it: %s", got)
	}
	m.Wake(e.sup.Account.ID)
	eventually(t, "the due email", func() bool { return e.state(t, ref) == store.StateActed })
}
