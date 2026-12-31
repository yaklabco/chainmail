package watch

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yaklabco/chainmail/internal/mailstore"
	"github.com/yaklabco/chainmail/internal/mailstore/fake"
)

// supPickyStore is a fake store whose passes, pooled and watch alike, fail
// with ErrUnavailable when refuse says so, and which records every request.
type supPickyStore struct {
	*fake.Store
	mu     sync.Mutex
	refuse func(req mailstore.SyncRequest, d mailstore.Delta) bool
	reqs   []mailstore.SyncRequest
}

// set changes what the store refuses. Nil refuses nothing.
func (s *supPickyStore) set(refuse func(mailstore.SyncRequest, mailstore.Delta) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse = refuse
}

// take returns the requests since the last take.
func (s *supPickyStore) take() []mailstore.SyncRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	reqs := s.reqs
	s.reqs = nil
	return reqs
}

func (s *supPickyStore) judge(req mailstore.SyncRequest, d mailstore.Delta, err error) (mailstore.Delta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, req)
	if err == nil && s.refuse != nil && s.refuse(req, d) {
		return mailstore.Delta{}, fmt.Errorf("%w: test: too much asked", mailstore.ErrUnavailable)
	}
	return d, err
}

func (s *supPickyStore) SyncFolder(ctx context.Context, folder string, req mailstore.SyncRequest) (mailstore.Delta, error) {
	d, err := s.Store.SyncFolder(ctx, folder, req)
	return s.judge(req, d, err)
}

func (s *supPickyStore) OpenWatch(ctx context.Context, folder string) (mailstore.WatchConn, error) {
	c, err := s.Store.OpenWatch(ctx, folder)
	if err != nil {
		return nil, err
	}
	return &supPickyConn{WatchConn: c, s: s}, nil
}

type supPickyConn struct {
	mailstore.WatchConn
	s *supPickyStore
}

func (c *supPickyConn) Sync(ctx context.Context, req mailstore.SyncRequest) (mailstore.Delta, error) {
	d, err := c.WatchConn.Sync(ctx, req)
	return c.s.judge(req, d, err)
}

// supRefuseOver refuses every pass that finds more than n new messages.
func supRefuseOver(n int) func(mailstore.SyncRequest, mailstore.Delta) bool {
	return func(_ mailstore.SyncRequest, d mailstore.Delta) bool { return len(d.New) > n }
}

// supBatchCap sets the engine's batch cap, so a test needs few messages.
func supBatchCap(n int) func(*SupervisorOptions) {
	return func(o *SupervisorOptions) { o.Engine.batch = n }
}

// supRefuseSweeps refuses every pass that asks for the whole UID set.
func supRefuseSweeps(req mailstore.SyncRequest, _ mailstore.Delta) bool { return req.Sweep }

func supBatches(reqs []mailstore.SyncRequest) []int {
	out := make([]int, len(reqs))
	for i, r := range reqs {
		out[i] = r.Batch
	}
	return out
}

// newPickyRig is a running supervisor polling Sent on a supPickyStore, past
// its first pass.
func newPickyRig(t *testing.T, tweak ...func(*SupervisorOptions)) (*supRig, *supPickyStore) {
	t.Helper()
	fs := supFake(false)
	r := newSupRig(t, fs, supAccount(t, "hostinger", nil, []string{"Sent"}), tweak...)
	st := &supPickyStore{Store: fs}
	r.store = st
	r.start()
	r.waitFor("Sent polling", supStatus("Sent", StatePolling))
	r.clock.expectAfter(t, r.sup.syncPoll)
	st.take()
	return r, st
}

// A pass that fails over new mail is not asked for the same batch again:
// the next asks for half, so a server that cannot answer a full batch still
// gets the folder up to date. The batch grows back as it succeeds, and a
// pass after that starts from a full one.
func TestSupervisorPollerAsksForLessAfterAFailedPass(t *testing.T) {
	t.Parallel()
	r, st := newPickyRig(t, supBatchCap(8))
	st.set(supRefuseOver(2))
	for i := range 4 {
		st.Add(supMsg("Sent", fmt.Sprintf("m%d", i)))
	}
	r.clock.Advance(r.sup.syncPoll) // 8 fails
	r.clock.expectAfter(t, Backoff(0, 0.5))
	r.clock.Advance(Backoff(0, 0.5)) // 4 fails
	r.clock.expectAfter(t, Backoff(1, 0.5))
	r.clock.Advance(Backoff(1, 0.5)) // 2, then the rest
	r.waitFor("Sent polling again", supStatus("Sent", StatePolling))
	r.clock.expectAfter(t, r.sup.syncPoll)
	if got, want := supBatches(st.take()), []int{8, 4, 2, 4}; !slices.Equal(got, want) {
		t.Errorf("batches asked for = %v, want %v", got, want)
	}
	if n := supCount(r.all(), supKind("Sent", KindNew)); n != 4 {
		t.Errorf("%d new events, want 4", n)
	}
	st.Add(supMsg("Sent", "after"))
	r.clock.Advance(r.sup.syncPoll)
	r.waitFor("new event for after", supNew("Sent", "after"))
	r.clock.expectAfter(t, r.sup.syncPoll)
	if got, want := supBatches(st.take()), []int{8}; !slices.Equal(got, want) {
		t.Errorf("batches after the recovery = %v, want %v", got, want)
	}
}

// A pass that fails part of the way through a backlog has made progress, so
// the next one comes after the shortest backoff again.
func TestSupervisorPollerProgressRestartsTheBackoff(t *testing.T) {
	t.Parallel()
	r, st := newPickyRig(t, supBatchCap(8))
	st.set(supRefuseOver(1))
	for i := range 6 {
		st.Add(supMsg("Sent", fmt.Sprintf("m%d", i)))
	}
	r.clock.Advance(r.sup.syncPoll) // 8 fails
	r.clock.expectAfter(t, Backoff(0, 0.5))
	r.clock.Advance(Backoff(0, 0.5)) // 4 fails
	r.clock.expectAfter(t, Backoff(1, 0.5))
	r.clock.Advance(Backoff(1, 0.5)) // 2 fails
	r.clock.expectAfter(t, Backoff(2, 0.5))
	r.clock.Advance(Backoff(2, 0.5)) // 1 lands, 2 fails
	r.clock.expectAfter(t, Backoff(0, 0.5))
	if got, want := supBatches(st.take()), []int{8, 4, 2, 1, 2}; !slices.Equal(got, want) {
		t.Errorf("batches asked for = %v, want %v", got, want)
	}
}

// The same holds for a watched folder: a connection whose pass committed a
// batch before it failed was worth it, so the next one comes soon.
func TestSupervisorWatchedFolderProgressRestartsTheBackoff(t *testing.T) {
	t.Parallel()
	fs := supFake(false)
	r := newSupRig(t, fs, supAccount(t, "hostinger", []string{"INBOX"}, []string{"INBOX"}), supBatchCap(4))
	st := &supPickyStore{Store: fs}
	r.store = st
	r.start()
	r.waitFor("INBOX watching", supStatus("INBOX", StateWatching))
	r.waitIdle("INBOX")
	st.set(supRefuseOver(1))
	fs.DropWatches()
	for i := range 5 {
		fs.Add(supMsg("INBOX", fmt.Sprintf("m%d", i)))
	}
	r.waitFor("INBOX reconnecting", supStatus("INBOX", StateReconnecting))
	// The drop, then batches of 4 and 2 fail. Each pass after that lands one
	// message and fails on the next two, until only one is left.
	for _, n := range []int{0, 1, 2, 0, 0, 0} {
		r.clock.expectAfter(t, Backoff(n, 0.5))
		r.clock.Advance(Backoff(n, 0.5))
	}
	r.waitFor("INBOX watching again", supStatus("INBOX", StateWatching))
	if n := supCount(r.all(), supKind("INBOX", KindNew)); n != 5 {
		t.Errorf("%d new events, want 5", n)
	}
}

// Failures of an outage, which STATUS meets, say nothing about the passes:
// the first pass to fail after one is tried again at once.
func TestSupervisorPollerOutageDoesNotLengthenThePassBackoff(t *testing.T) {
	t.Parallel()
	r, st := newPickyRig(t)
	st.Add(supMsg("Sent", "news"))
	st.Fail("FolderState", fmt.Errorf("%w: test outage", mailstore.ErrUnavailable))
	r.clock.Advance(r.sup.syncPoll)
	for n := range 12 {
		wait := min(Backoff(n, 0.5), r.sup.syncPoll)
		r.clock.expectAfter(t, wait)
		if n == 11 {
			st.Fail("FolderState", nil)
			st.set(func(mailstore.SyncRequest, mailstore.Delta) bool { return true })
		}
		r.clock.Advance(wait)
	}
	r.clock.expectAfter(t, Backoff(0, 0.5))
	st.set(nil)
	r.clock.Advance(Backoff(0, 0.5))
	r.waitFor("new event for news", supNew("Sent", "news"))
}

// While every pass fails, the wait between two grows past the wait before a
// failed sweep is due again. The pass after a failed sweep still goes
// without it, so once the server answers all but the sweep, new mail needs
// no more than two tries.
func TestSupervisorPollerSweepsNeverTakeEveryTurn(t *testing.T) {
	t.Parallel()
	r, st := newPickyRig(t)
	st.set(func(mailstore.SyncRequest, mailstore.Delta) bool { return true })
	st.Add(supMsg("Sent", "news"))
	r.clock.Advance(r.sup.syncPoll)
	for n := range 14 {
		wait := min(time.Second<<n, r.sup.settings.ExpungeSweep)
		r.clock.expectAfter(t, wait)
		r.clock.Advance(wait)
	}
	r.clock.expectAfter(t, r.sup.settings.ExpungeSweep)
	reqs := st.take()
	for i := 1; i < len(reqs); i++ {
		if reqs[i-1].Sweep && reqs[i].Sweep {
			t.Errorf("passes %d and %d both swept, want none after a failed sweep to", i-1, i)
		}
	}
	st.set(supRefuseSweeps)
	r.clock.Advance(r.sup.settings.ExpungeSweep)
	if len(reqs) > 0 && !reqs[len(reqs)-1].Sweep {
		// This try swept, so the next is the one without.
		r.clock.expectAfter(t, r.sup.settings.ExpungeSweep)
		r.clock.Advance(r.sup.settings.ExpungeSweep)
	}
	r.waitFor("new event for news", supNew("Sent", "news"))
}

// A polled folder with a backlog the server takes long over does not keep
// the account's other folders waiting until it is done: the pass stops after
// a part of sync.poll, the others get their turn, and it goes on.
func TestSupervisorPollerSharesItsTimeOnABacklog(t *testing.T) {
	t.Parallel()
	fs := supFake(false)
	r := newSupRig(t, fs, supAccount(t, "hostinger", nil, []string{"Archive", "Sent"}), supBatchCap(1))
	st := &supPickyStore{Store: fs}
	r.store = st
	r.start()
	r.waitSeen("Archive polling", supStatus("Archive", StatePolling))
	r.waitSeen("Sent polling", supStatus("Sent", StatePolling))
	r.clock.expectAfter(t, r.sup.syncPoll)
	st.set(func(mailstore.SyncRequest, mailstore.Delta) bool {
		r.clock.Advance(time.Minute) // each batch takes a minute
		return false
	})
	for i := range 6 {
		fs.Add(supMsg("Archive", fmt.Sprintf("m%d", i)))
	}
	fs.Add(supMsg("Sent", "waiting"))
	r.clock.Advance(r.sup.syncPoll)
	r.waitFor("the end of the backlog", supNew("Archive", "m5"))
	var order []string
	for _, e := range r.all() {
		if e.Kind == KindNew {
			order = append(order, e.Message.Subject)
		}
	}
	// 5m/4 lets a pass begin a second batch, and not a third.
	if want := []string{"m0", "m1", "waiting", "m2", "m3", "m4", "m5"}; !slices.Equal(order, want) {
		t.Errorf("new events in order %v, want %v", order, want)
	}
}

// A pass that keeps failing while STATUS answers costs the server the same
// work each time, so it backs off to expunge_sweep, past sync.poll. An
// outage, which STATUS meets first, does not (TestSupervisorPollerBacksOffOutages).
func TestSupervisorPollerSpacesOutAPassThatKeepsFailing(t *testing.T) {
	t.Parallel()
	r, st := newPickyRig(t)
	st.set(func(mailstore.SyncRequest, mailstore.Delta) bool { return true })
	st.Add(supMsg("Sent", "stuck"))
	r.clock.Advance(r.sup.syncPoll)
	tries := 0
	for start := r.clock.Now(); r.clock.Now().Sub(start) < 12*time.Hour; tries++ {
		wait := min(time.Second<<min(tries, 20), r.sup.settings.ExpungeSweep)
		r.clock.expectAfter(t, wait)
		r.clock.Advance(wait)
	}
	r.clock.expectAfter(t, r.sup.settings.ExpungeSweep)
	// 12 waits of 1s to 2048s, then one an hour.
	if got := len(st.take()); got != tries+1 || got > 26 {
		t.Errorf("%d passes in 12 hours after %d waits, want one per wait and at most 26", got, tries)
	}
	st.set(nil)
	r.clock.Advance(r.sup.settings.ExpungeSweep)
	r.waitFor("new event once the server answers", supNew("Sent", "stuck"))
}

// A sweep the server cannot answer does not hold up new mail: the next pass
// goes without it, and the sweep is tried again later, less and less often.
// Mail expunged meanwhile is reported once a sweep gets through.
func TestSupervisorPollerFailedSweepDoesNotHoldUpNewMail(t *testing.T) {
	t.Parallel()
	r, st := newPickyRig(t)
	gone := st.Add(supMsg("Sent", "gone"))
	r.clock.Advance(r.sup.syncPoll)
	r.waitFor("new event for gone", supNew("Sent", "gone"))
	r.clock.expectAfter(t, r.sup.syncPoll)
	st.take()

	st.set(supRefuseSweeps)
	st.ExternalExpunge("Sent", gone.UID)
	st.Add(supMsg("Sent", "news"))
	r.clock.Advance(time.Hour) // a sweep is due
	r.waitFor("Sent reconnecting", supStatus("Sent", StateReconnecting))
	r.clock.expectAfter(t, Backoff(0, 0.5))
	r.clock.Advance(Backoff(0, 0.5))
	r.waitFor("new event for news", supNew("Sent", "news"))
	r.waitFor("Sent polling again", supStatus("Sent", StatePolling))
	r.clock.expectAfter(t, r.sup.syncPoll)
	reqs := st.take()
	if len(reqs) != 2 || !reqs[0].Sweep || reqs[1].Sweep {
		t.Errorf("requests = %+v, want a sweep, then a pass without one", reqs)
	}

	st.set(nil)
	r.clock.Advance(r.sup.syncPoll)
	if e := r.waitFor("expunged event", supKind("Sent", KindExpunged)); e.Ref != gone.String() {
		t.Errorf("expunged ref = %q, want %q", e.Ref, gone.String())
	}
}

// A sweep that keeps failing is due again after sync.poll, then twice as
// long each time up to expunge_sweep. One that gets through, even in a pass
// that fails later on, puts the folder back on its hourly schedule.
func TestSweepRetriesSpaceOut(t *testing.T) {
	t.Parallel()
	s := newSupRig(t, supFake(false), supAccount(t, "hostinger", nil, []string{"Sent"})).sup
	failed := fmt.Errorf("%w: test", errSync)
	sweep := PassOptions{Sweep: true}
	var p folderPasses
	now := supStart
	if at := s.sweepAt(&p); at.After(now) {
		t.Errorf("first sweep due at %v, want at once", at)
	}
	for i, want := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour} {
		if s.notePass(&p, sweep, PassResult{}, 500, failed, now) {
			t.Errorf("failure %d counts as a sweep", i+1)
		}
		if s.sweepDue(&p, now.Add(24*time.Hour)) {
			t.Errorf("after failure %d the next pass sweeps, want one without first", i+1)
		}
		// A pass without the sweep changes nothing about when it is due.
		s.notePass(&p, PassOptions{}, PassResult{Batches: 1}, 500, nil, now.Add(time.Second))
		at := s.sweepAt(&p)
		if got := at.Sub(now); got != want {
			t.Errorf("after failure %d the sweep is due in %v, want %v", i+1, got, want)
		}
		now = at
	}
	if !s.notePass(&p, sweep, PassResult{Batches: 1}, 500, failed, now) {
		t.Error("a sweep whose batch was committed does not count")
	}
	if got := s.sweepAt(&p).Sub(now); got != time.Hour {
		t.Errorf("after a sweep the next is due in %v, want 1h", got)
	}
	s.notePass(&p, sweep, PassResult{}, 500, failed, now)
	if got := s.sweepAt(&p).Sub(now); got != 5*time.Minute {
		t.Errorf("after a sweep, a failure is due again in %v, want 5m", got)
	}
}

// The same holds for a watched folder, whose every connection starts with a
// sweep: after one fails, the next connection goes without.
func TestSupervisorWatchedFolderGoesOnAfterAFailedSweep(t *testing.T) {
	t.Parallel()
	fs := supFake(false)
	r := newSupRig(t, fs, supAccount(t, "hostinger", []string{"INBOX"}, []string{"INBOX"}))
	st := &supPickyStore{Store: fs}
	r.store = st
	gone := fs.Add(supMsg("INBOX", "gone"))
	r.start()
	r.waitFor("INBOX watching", supStatus("INBOX", StateWatching))
	r.waitIdle("INBOX")

	st.set(supRefuseSweeps)
	fs.ExternalExpunge("INBOX", gone.UID)
	fs.DropWatches()
	fs.Add(supMsg("INBOX", "news"))
	r.waitFor("INBOX reconnecting", supStatus("INBOX", StateReconnecting))
	r.clock.expectAfter(t, Backoff(0, 0.5))
	st.take()
	r.clock.Advance(Backoff(0, 0.5)) // the reconnect sweeps and fails
	r.clock.expectAfter(t, Backoff(1, 0.5))
	r.clock.Advance(Backoff(1, 0.5)) // this one does not sweep
	r.waitFor("new event for news", supNew("INBOX", "news"))
	r.waitFor("INBOX watching again", supStatus("INBOX", StateWatching))
	r.waitIdle("INBOX")
	reqs := st.take()
	if len(reqs) != 2 || !reqs[0].Sweep || reqs[1].Sweep {
		t.Errorf("requests = %+v, want a sweep, then a pass without one", reqs)
	}

	// The sweep is still owed, and runs on the open connection.
	st.set(nil)
	r.clock.Advance(r.sup.syncPoll)
	if e := r.waitFor("expunged event", supKind("INBOX", KindExpunged)); e.Ref != gone.String() {
		t.Errorf("expunged ref = %q, want %q", e.Ref, gone.String())
	}
}

// A batch that takes the folder's whole turn still counts as one that
// committed, so the next turn asks for twice as much. The folder is not
// reported as polling until it has caught up: the cache answers searches for
// a polling folder as complete.
func TestSupervisorPollerCatchesUpOverManyTurns(t *testing.T) {
	t.Parallel()
	r, st := newPickyRig(t, supBatchCap(8))
	st.set(supRefuseOver(0))
	for i := range 12 {
		st.Add(supMsg("Sent", fmt.Sprintf("m%d", i)))
	}
	r.clock.Advance(r.sup.syncPoll)
	for n := range 4 { // batches of 8, 4, 2 and 1 fail
		r.clock.expectAfter(t, Backoff(n, 0.5))
		if n == 3 {
			break
		}
		r.clock.Advance(Backoff(n, 0.5))
	}
	st.take()
	var states []Status
	st.set(func(mailstore.SyncRequest, mailstore.Delta) bool {
		states = append(states, r.row("Sent").State)
		r.clock.Advance(r.sup.syncPoll / pollShare)
		return false
	})
	r.clock.Advance(Backoff(3, 0.5))
	r.waitFor("Sent polling again", supStatus("Sent", StatePolling))
	if got, want := supBatches(st.take()), []int{1, 2, 4, 8}; !slices.Equal(got, want) {
		t.Errorf("batches asked for = %v, want %v", got, want)
	}
	if want := slices.Repeat([]Status{StateReconnecting}, 4); !slices.Equal(states, want) {
		t.Errorf("states during the catch-up = %v, want %v", states, want)
	}
	if n := supCount(r.all(), supKind("Sent", KindNew)); n != 12 {
		t.Errorf("%d new events, want 12", n)
	}
}

// A watched folder that catches up over many short connections does not
// sweep on every one. The sweep each owes waits until the floor after the
// last, and still finds mail expunged between two connections.
func TestSupervisorWatchedFolderCatchUpDoesNotSweepEachTime(t *testing.T) {
	t.Parallel()
	fs := supFake(false)
	r := newSupRig(t, fs, supAccount(t, "hostinger", []string{"INBOX"}, []string{"INBOX"}), supBatchCap(4))
	st := &supPickyStore{Store: fs}
	r.store = st
	gone := fs.Add(supMsg("INBOX", "gone"))
	r.start()
	r.waitFor("INBOX watching", supStatus("INBOX", StateWatching)) // its baseline saw the whole folder
	r.waitIdle("INBOX")
	st.take()
	st.set(supRefuseOver(1))
	for i := range 5 {
		fs.Add(supMsg("INBOX", fmt.Sprintf("m%d", i)))
	}
	// Batches of 4 and 2 fail. Each pass after that lands one message and
	// fails on the next two, until only one is left.
	for i, n := range []int{0, 1, 0, 0, 0} {
		r.clock.expectAfter(t, Backoff(n, 0.5))
		if i == 0 {
			fs.ExternalExpunge("INBOX", gone.UID) // no connection hears it
		}
		r.clock.Advance(Backoff(n, 0.5))
	}
	r.waitFor("INBOX watching again", supStatus("INBOX", StateWatching))
	r.waitIdle("INBOX")
	if slices.ContainsFunc(st.take(), func(req mailstore.SyncRequest) bool { return req.Sweep }) {
		t.Error("a reconnect during the catch-up swept, seconds after the last sweep")
	}
	r.clock.Advance(r.sup.sweepFloor)
	if e := r.waitFor("expunged event", supKind("INBOX", KindExpunged)); e.Ref != gone.String() {
		t.Errorf("expunged ref = %q, want %q", e.Ref, gone.String())
	}
}

// On a server that raises HIGHESTMODSEQ for an expunge too, a STATUS equal
// to the one before the last sweep proves a sweep would find nothing, so an
// unchanged folder costs one STATUS a poll however long it stays so.
func TestSupervisorSkipsASweepOfAnUnchangedFolder(t *testing.T) {
	t.Parallel()
	for _, qresync := range []bool{true, false} {
		t.Run(fmt.Sprintf("qresync %v", qresync), func(t *testing.T) {
			t.Parallel()
			fs := supFake(false)
			fs.SetQResync(qresync)
			gone := fs.Add(supMsg("Sent", "gone"))
			acct := supAccount(t, "hostinger", nil, []string{"Sent"})
			r := newSupRig(t, fs, acct)
			r.start()
			r.waitFor("Sent polling", supStatus("Sent", StatePolling))
			r.clock.expectAfter(t, acct.SyncPoll)
			tick := func(d time.Duration) {
				t.Helper()
				for end := r.clock.Now().Add(d); r.clock.Now().Before(end); {
					r.clock.Advance(acct.SyncPoll)
					r.clock.expectAfter(t, acct.SyncPoll)
				}
			}
			syncs := fs.Calls("SyncFolder")
			tick(3 * time.Hour)
			want := 3
			if qresync {
				want = 0
			}
			if got := fs.Calls("SyncFolder") - syncs; got != want {
				t.Errorf("%d passes over an unchanged folder in 3 hours, want %d", got, want)
			}
			row := r.row("Sent")
			if now := r.clock.Now(); !row.LastSyncAt.Equal(now) || !row.LastSweepAt.Equal(now) {
				t.Errorf("last_sync_at %v, last_sweep_at %v, want both %v", row.LastSyncAt, row.LastSweepAt, now)
			}

			// STATUS stands in for a sweep for a day at most, in case the
			// server does not keep its promise.
			syncs = fs.Calls("SyncFolder")
			tick(22 * time.Hour)
			if got := fs.Calls("SyncFolder") - syncs; qresync && got != 1 {
				t.Errorf("%d passes over an unchanged folder in the rest of a day, want 1", got)
			}

			// The poll after the expunge runs a pass that does not sweep. The
			// folder is unchanged from there on, but it did change since the
			// last sweep, so the next one that is due runs.
			fs.ExternalExpunge("Sent", gone.UID)
			tick(acct.SyncPoll)
			if n := supCount(r.all(), supKind("Sent", KindExpunged)); n != 0 {
				t.Fatalf("%d expunged events before the sweep, want 0", n)
			}
			tick(time.Hour)
			if e := r.waitFor("expunged event", supKind("Sent", KindExpunged)); e.Ref != gone.String() {
				t.Errorf("expunged ref = %q, want %q", e.Ref, gone.String())
			}
		})
	}
}

// A failed poll logs which step failed and, for a pass, what it asked for
// and how long it took, so a pass that is too slow can be told from a server
// that is down.
func TestSupervisorPollerLogsTheFailedStep(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	r, st := newPickyRig(t, func(o *SupervisorOptions) { o.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
	st.set(func(mailstore.SyncRequest, mailstore.Delta) bool { return true })
	st.Add(supMsg("Sent", "news"))
	r.clock.Advance(r.sup.syncPoll)
	r.clock.expectAfter(t, Backoff(0, 0.5))
	st.Fail("FolderState", fmt.Errorf("%w: test outage", mailstore.ErrUnavailable))
	r.clock.Advance(Backoff(0, 0.5))
	r.clock.expectAfter(t, Backoff(0, 0.5)) // an outage counts from its own start
	got := logs.String()
	for _, want := range []string{
		`msg="polling a folder failed" account=acme folder=Sent reason=unavailable step=pass took=0s sweep=false batch=500 batches=0`,
		`msg="polling a folder failed" account=acme folder=Sent reason=unavailable step=status`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("logs =\n%s\nwant a line with\n%s", got, want)
		}
	}
}
