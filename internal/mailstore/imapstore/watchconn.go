package imapstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yaklabco/chainmail/internal/imap"
	"github.com/yaklabco/chainmail/internal/imap/imapclient"
	"github.com/yaklabco/chainmail/internal/mailstore"
)

var _ mailstore.Watcher = (*Store)(nil)

// OpenWatch implements mailstore.Watcher. The connection logs in through
// the same login gate and credentials as the pool, outside the pool: it
// takes no pool slot, and OpenConns and ConnPeak count it. Store.Close closes it under
// its owner without waiting for the owner to stop, so a watcher that is
// syncing or idling on it gets ErrUnavailable and dials again, through
// whatever store it holds by then.
func (s *Store) OpenWatch(ctx context.Context, folder string) (mailstore.WatchConn, error) {
	s.mu.Lock()
	if s.watchesClosed {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %w", mailstore.ErrUnavailable, errPoolClosed)
	}
	s.pool.holdOutside()
	s.mu.Unlock()
	w := &watchConn{s: s, folder: folder, signal: make(chan struct{}, 1)}
	// A refusal only inferred to be the session limit makes room, as for
	// a stated one, but records nothing, and the pool gives up its seat
	// under the login gate, before another dial can take it.
	var retire []*conn
	c, err := s.connectWith(ctx, w.handler(), &seatHooks{
		capped: func() { _, retire = s.pool.softCap(true, false) },
	})
	if err != nil {
		s.pool.releaseOutside()
		for _, r := range retire {
			s.pool.logout(r)
		}
		if errors.Is(err, mailstore.ErrConnLimit) {
			s.makeRoomForWatch()
		}
		return nil, s.watchError(err)
	}
	s.pool.loginSucceeded() // counted as outside since its dial began
	w.c = c
	w.idle = c.client().Caps().Has(imap.CapIdle)
	s.mu.Lock()
	closed := s.watchesClosed
	s.watches[w] = struct{}{}
	s.mu.Unlock()
	if closed {
		_ = w.Close() // the store closed while this one dialed
		return nil, fmt.Errorf("%w: %w", mailstore.ErrUnavailable, errPoolClosed)
	}
	if _, err := s.selectForSync(ctx, c, folder); err != nil {
		_ = w.Close() // the SELECT failure is the one to report
		return nil, s.watchError(err)
	}
	return w, nil
}

// makeRoomForWatch answers a watch connection the server refused for
// being over its connection limit. Watchers never shrink, so the pool gives
// up a slot (pool.yieldSlot): an idle connection logs out before this
// returns, so the watcher's next dial can get in, and a borrowed one over
// the cap logs out when it comes back. Only a pool that was at its cap
// tells OnConnLimit its new cap, which with the account's watchers adds up
// to what the server accepted: a refusal while the pool sat below its cap,
// or held nothing, says nothing about the pool, and a cap stored from it
// would hold the pool down until the next probe. The supervisor logs the
// refusal, so the store does not.
func (s *Store) makeRoomForWatch() {
	n, retire, atCap := s.pool.yieldSlot()
	for _, c := range retire {
		s.pool.logout(c)
	}
	if atCap && s.opts.OnConnLimit != nil {
		s.opts.OnConnLimit(n)
	}
}

// watchError is what a watch connection's caller sees for err: a dropped
// connection, or one that timed out, is the account being unavailable, as
// is a refusal from the server, as serverError says.
func (s *Store) watchError(err error) error {
	if errors.Is(err, errConnLost) && !errors.Is(err, mailstore.ErrUnavailable) {
		return fmt.Errorf("%w: %s: %w", mailstore.ErrUnavailable, s.acct.Name, err)
	}
	return s.serverError(err)
}

// closeWatches refuses new watch connections and logs out the open ones,
// in parallel.
func (s *Store) closeWatches() error {
	s.mu.Lock()
	s.watchesClosed = true
	open := slices.Collect(maps.Keys(s.watches))
	s.mu.Unlock()
	errs := make([]error, len(open))
	var wg sync.WaitGroup
	for i, w := range open {
		wg.Go(func() { errs[i] = w.Close() })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// forgetWatch drops a watch connection that has logged out.
func (s *Store) forgetWatch(w *watchConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.watches, w)
	s.pool.releaseOutside()
}

// watchConn is a mailstore.WatchConn: a connection outside the pool that
// stays selected on one folder and hears what the server reports
// unprompted.
type watchConn struct {
	s      *Store
	folder string
	c      *conn
	// idle is whether the server advertised IDLE when the connection opened.
	// Capabilities hold for the whole session, and asking the client again
	// after the connection drops gets none, which would read as a server
	// without IDLE.
	idle bool

	mu sync.Mutex
	// pending is what the server reported since Idle last took it.
	pending mailstore.Wake
	// signal holds a token once pending has a report.
	signal chan struct{}

	// last is what the connection's last successful Sync saw, and hasLast
	// whether there was one. Only the owner's goroutine, which runs Sync,
	// uses them.
	last    passView
	hasLast bool

	// idling is set while IDLE may be running, so Close shuts the socket
	// rather than queue LOGOUT behind an IDLE that only DONE would end.
	idling atomic.Bool
	// aborted is set by Abort, after which Close does not log out.
	aborted atomic.Bool
	// spent is set by a Sync whose new mail the server sent in a form
	// chainmail cannot read, which ended the connection. Only the owner's
	// goroutine uses it.
	spent bool

	closeOnce sync.Once
	closeErr  error
}

// handler hears EXISTS, EXPUNGE and FETCH that no command asked for. It
// runs on the client's goroutines, so it only records the report.
func (w *watchConn) handler() *imapclient.UnilateralDataHandler {
	return &imapclient.UnilateralDataHandler{
		Mailbox: func(data *imapclient.UnilateralDataMailbox) {
			if data.NumMessages != nil {
				w.report(false)
			}
		},
		Expunge: func(uint32) { w.report(true) },
		Fetch: func(msg *imapclient.FetchMessageData) {
			_, _ = msg.Collect() // reading the message lets the client go on; only the report matters
			w.report(false)
		},
	}
}

func (w *watchConn) report(expunged bool) {
	w.mu.Lock()
	w.pending.Changed = true
	w.pending.Expunged = w.pending.Expunged || expunged
	w.mu.Unlock()
	select {
	case w.signal <- struct{}{}:
	default: // a token is already waiting
	}
}

// take returns the pending report and clears it.
func (w *watchConn) take() mailstore.Wake {
	w.mu.Lock()
	defer w.mu.Unlock()
	wake := w.pending
	w.pending = mailstore.Wake{}
	select {
	case <-w.signal:
	default:
	}
	return wake
}

// Sync implements mailstore.WatchConn. It does not retry: a dropped
// connection is ErrUnavailable, and the caller dials again.
//
// A pass that finds fewer messages than the last pass on the connection
// plus the new mail between them reports an expunge, as if the server had
// sent one, so the next Idle returns it at once. Gmail tells an IDLE of an
// expunge late, and the SELECT that starts each pass drops what it had not
// said yet, so an IDLE that ends early, as on the Google presets, could
// otherwise miss every one.
func (w *watchConn) Sync(ctx context.Context, req mailstore.SyncRequest) (mailstore.Delta, error) {
	view := passView{since: w.last.uidNext}
	d, unread, err := w.s.syncPass(ctx, w.c, w.folder, req, &view)
	if err == nil && len(unread) > 0 {
		// The watch connection died on a message the server sent in a form
		// chainmail cannot read. The pool reads the new mail again and
		// isolates that message. NeedsRedial then tells the watcher to
		// dial again rather than Idle on a dead connection.
		w.spent = true
		err = w.s.readNew(ctx, w.folder, req, &d, unread)
	}
	if err != nil {
		return mailstore.Delta{}, w.s.watchError(err)
	}
	if w.hasLast && unannouncedExpunge(w.last, view) {
		w.report(true)
	}
	w.last, w.hasLast = view, true
	return d, nil
}

var _ mailstore.Redialer = (*watchConn)(nil)

// NeedsRedial implements mailstore.Redialer: a Sync met new mail the server
// sent in a form chainmail cannot read, which ended the connection, or the
// connection is dead for another reason a Sync did not report, such as a
// malformed text sample that only cost the snippets.
func (w *watchConn) NeedsRedial() bool { return w.spent || w.c.Dead() }

// unannouncedExpunge reports whether a message the pass before saw has left
// the folder: the messages now are fewer than those then plus the new ones
// since. A UIDVALIDITY change, or a pass that did not count every new UID,
// proves nothing. A message that arrived and left between the passes counts
// in neither, and one that left between this SELECT and its SEARCH only
// lowers the count, so the answer is never a false yes.
func unannouncedExpunge(prev, now passView) bool {
	if now.uidValidity != prev.uidValidity || now.uidNext < prev.uidNext {
		return false
	}
	added := uint32(0)
	if now.uidNext > prev.uidNext {
		if !now.counted {
			return false
		}
		added = now.added
	}
	return now.exists < prev.exists+added
}

// IdleSupported implements mailstore.WatchConn.
func (w *watchConn) IdleSupported() bool { return w.idle }

// Idle implements mailstore.WatchConn. A report that arrived since Idle last
// returned, during a Sync included, makes it return at once without IDLE.
// Starting IDLE and ending it with DONE are commands, each bounded by the
// command timeout and neither cut short by ctx; the wait between them is
// bounded only by limit and ctx. When ctx ends, even before the server has
// answered IDLE, Idle still waits for the answer, sends DONE and waits for
// IDLE to complete, then returns ctx.Err() with the folder still selected,
// so the next Sync works. A DONE that fails leaves the connection dead and
// returns the failure.
func (w *watchConn) Idle(ctx context.Context, limit time.Duration) (mailstore.Wake, error) {
	if !w.IdleSupported() {
		return mailstore.Wake{}, fmt.Errorf("%w: %s does not offer IDLE", mailstore.ErrUnsupported, w.s.acct.Name)
	}
	if err := ctx.Err(); err != nil {
		return mailstore.Wake{}, err
	}
	if wake := w.take(); wake.Changed {
		return wake, nil
	}
	if limit <= 0 {
		return mailstore.Wake{}, nil
	}
	w.idling.Store(true)
	defer w.idling.Store(false)
	// Cancelling while the server has yet to answer IDLE would shut the
	// connection, so ctx ends the wait below instead, after which DONE ends
	// IDLE cleanly.
	var cmd *imapclient.IdleCommand
	if err := w.c.do(context.WithoutCancel(ctx), func() error {
		var err error
		cmd, err = w.c.client().Idle()
		return err
	}); err != nil {
		return mailstore.Wake{}, w.s.watchError(err)
	}
	select {
	case <-w.signal:
	case <-w.s.after(limit):
	case <-ctx.Done():
	case <-w.c.client().Closed():
	}
	if err := w.c.do(context.WithoutCancel(ctx), func() error {
		if err := cmd.Close(); err != nil {
			return err
		}
		return cmd.Wait()
	}); err != nil {
		w.c.dead.Store(true) // a server that refused DONE is in no known state
		return mailstore.Wake{}, w.s.watchError(err)
	}
	if err := ctx.Err(); err != nil {
		return mailstore.Wake{}, err
	}
	return w.take(), nil
}

// Close implements mailstore.WatchConn. It logs out, bounded by the
// session's close timeout of 5 seconds, and is safe to call more than once.
// Store.Close calls it while the owner may still be using the connection:
// it marks the connection dead first, so the owner's next command fails at
// once, and shuts the socket instead of logging out when IDLE may be
// running, so neither waits on the other. After Abort it only shuts the
// socket too.
func (w *watchConn) Close() error {
	w.closeOnce.Do(func() {
		w.c.dead.Store(true)
		if w.idling.Load() || w.aborted.Load() {
			w.c.kill()
		} else {
			w.closeErr = w.c.Close()
		}
		w.s.forgetWatch(w)
	})
	return w.closeErr
}

var _ mailstore.Aborter = (*watchConn)(nil)

// Abort implements mailstore.Aborter. It shuts the socket without logging
// out, so an Idle waiting for DONE's completion, or a Close waiting for
// LOGOUT's answer, returns at once with an error. It is idempotent and safe
// while Idle, Sync or Close run. It does not release the connection: Close
// still does, and after Abort it does not wait on the server.
func (w *watchConn) Abort() {
	w.aborted.Store(true)
	w.c.kill()
}
