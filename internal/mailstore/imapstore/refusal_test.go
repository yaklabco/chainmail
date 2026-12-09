package imapstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yaklabco/chainmail/internal/auth"
	"github.com/yaklabco/chainmail/internal/config"
	"github.com/yaklabco/chainmail/internal/imap"
	"github.com/yaklabco/chainmail/internal/mailstore"
	"github.com/yaklabco/chainmail/internal/provider"
	"github.com/yaklabco/chainmail/internal/testutil/imaptest"
	"github.com/yaklabco/chainmail/internal/testutil/tlstest"
)

// bareNO is a refusal with no response code, which some servers send for a
// wrong password and others for a full session table.
var bareNO = &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Authentication failed"}

// secretMap is a vault for auth.Manager.
type secretMap struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (s *secretMap) Get(name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[name]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("no secret %s: %w", name, errNoSecret)
}

func (s *secretMap) Set(name string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[name] = value
	return nil
}

var errNoSecret = errors.New("not found")

// managed is a store whose credentials come from a real auth.Manager.
type managed struct {
	s     *Store
	m     *auth.Manager
	clock *testClock
}

func newManaged(t *testing.T, ca *tlstest.CA, ep provider.Endpoint, password string, opts Options) managed {
	t.Helper()
	cfg, err := config.Parse(fmt.Appendf(nil, `
[accounts.host]
provider = "custom"
address = "host@example.test"
imap = { host = "127.0.0.1", port = %d, security = "tls" }
smtp = { host = "127.0.0.1", port = 1, security = "tls" }
`, ep.Port))
	if err != nil {
		t.Fatal(err)
	}
	acct, err := cfg.Account("host")
	if err != nil {
		t.Fatal(err)
	}
	clock := &testClock{t: time.Date(2026, 12, 9, 15, 41, 32, 0, time.UTC)}
	vault := &secretMap{m: map[string][]byte{auth.PasswordSecret("host"): []byte(password)}}
	m := auth.NewManager(cfg, vault, auth.WithClock(clock.now))
	opts.RootCAs = ca.Pool
	if opts.Backoff == nil {
		opts.Backoff = noBackoff
	}
	if opts.Now == nil {
		// The store runs on the test's clock too, so the pool's soft cap
		// lapses as the simulated time passes.
		opts.Now = clock.now
	}
	s := New(acct, m, opts)
	// The fake server stops counting a session within milliseconds of its
	// LOGOUT, so a password check need not wait long for the seat.
	s.seatSettle = 20 * time.Millisecond
	t.Cleanup(func() { _ = s.Close() })
	return managed{s: s, m: m, clock: clock}
}

func (mg managed) state(t *testing.T) auth.State {
	t.Helper()
	st, err := mg.m.State("host")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// dropPooled logs out every idle pooled connection, so the next call dials.
func (mg managed) dropPooled(t *testing.T) {
	t.Helper()
	c, err := mg.s.borrow(t.Context(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	c.kill()
	mg.s.release(c)
	if n := mg.s.OpenConns(); n != 0 {
		t.Fatalf("open connections = %d after dropping the pooled one, want 0", n)
	}
}

func TestStoreProvenPasswordSurvivesATransientRefusal(t *testing.T) {
	t.Parallel()
	var (
		logins atomic.Int32
		refuse atomic.Bool
	)
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", Logins: &logins,
		Refuse: func() error {
			if refuse.Load() {
				return bareNO
			}
			return nil
		},
	})
	mg := newManaged(t, ca, ep, "pw", Options{})
	if _, err := mg.s.ListFolders(t.Context()); err != nil {
		t.Fatalf("first ListFolders: %v", err)
	}
	mg.dropPooled(t)

	// The server refuses one login with a bare NO, as Mailwright does at
	// its session cap or on a passing fault.
	refuse.Store(true)
	before := logins.Load()
	_, err := mg.s.ListFolders(t.Context())
	if !errors.Is(err, mailstore.ErrUnavailable) || errors.Is(err, auth.ErrRejected) || errors.Is(err, auth.ErrAuthRequired) {
		t.Fatalf("ListFolders after a refusal = %v, want unavailable and neither rejected nor auth required", err)
	}
	if st := mg.state(t); st.Required || !st.Retrying {
		t.Fatalf("State = %+v, want retrying, not required", st)
	}
	// Until the backoff passes, nothing sends the password.
	for range 3 {
		if _, err := mg.s.ListFolders(t.Context()); !errors.Is(err, mailstore.ErrUnavailable) || !errors.Is(err, auth.ErrRetrying) {
			t.Fatalf("ListFolders while retrying = %v, want unavailable and retrying", err)
		}
	}
	if n := logins.Load() - before; n != 1 {
		t.Errorf("logins while retrying = %d, want 1: only the refused one", n)
	}

	refuse.Store(false)
	mg.clock.advance(2 * time.Minute)
	if _, err := mg.s.ListFolders(t.Context()); err != nil {
		t.Fatalf("ListFolders after the backoff: %v", err)
	}
	if st := mg.state(t); st.Required || st.Retrying {
		t.Errorf("State = %+v, want ok after a login got in", st)
	}
}

func TestStoreNeverProvenPasswordParksOnABareNO(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{Username: "host@example.test", Password: "right", Logins: &logins})
	mg := newManaged(t, ca, ep, "typo", Options{})
	_, err := mg.s.ListFolders(t.Context())
	var rejected *auth.RejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("ListFolders = %v, want a RejectedError", err)
	}
	var ie *imap.Error
	if !errors.As(err, &ie) {
		t.Errorf("ListFolders = %v, want the server's reply kept in the chain", err)
	}
	if st := mg.state(t); !st.Required {
		t.Errorf("State = %+v, want required", st)
	}
	if _, err := mg.s.ListFolders(t.Context()); !errors.Is(err, auth.ErrAuthRequired) {
		t.Errorf("second ListFolders = %v, want ErrAuthRequired", err)
	}
	if n := logins.Load(); n != 1 {
		t.Errorf("logins = %d, want 1", n)
	}
}

func TestStoreProvenPasswordParksWhenRefusalsPersist(t *testing.T) {
	t.Parallel()
	var (
		logins atomic.Int32
		refuse atomic.Bool
	)
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", Logins: &logins,
		Refuse: func() error {
			if refuse.Load() {
				return bareNO
			}
			return nil
		},
	})
	mg := newManaged(t, ca, ep, "pw", Options{})
	if _, err := mg.s.ListFolders(t.Context()); err != nil {
		t.Fatal(err)
	}
	mg.dropPooled(t)
	refuse.Store(true)
	before := logins.Load()
	for _, wait := range []time.Duration{0, 2 * time.Minute, 10 * time.Minute} {
		mg.clock.advance(wait)
		if _, err := mg.s.ListFolders(t.Context()); !errors.Is(err, mailstore.ErrUnavailable) || errors.Is(err, auth.ErrRejected) {
			t.Fatalf("ListFolders after %v = %v, want unavailable", wait, err)
		}
	}
	mg.clock.advance(30 * time.Minute)
	if _, err := mg.s.ListFolders(t.Context()); !errors.Is(err, auth.ErrRejected) {
		t.Fatalf("fourth refused ListFolders = %v, want ErrRejected: the account parks", err)
	}
	if st := mg.state(t); !st.Required {
		t.Errorf("State = %+v, want required", st)
	}
	if n := logins.Load() - before; n != 4 {
		t.Errorf("refused logins = %d, want 4", n)
	}
}

func TestStoreProbeAtTheSessionCapIsALimit(t *testing.T) {
	t.Parallel()
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", MaxConns: 3, LimitError: bareNO,
	})
	mg := newManaged(t, ca, ep, "pw", Options{})
	var conns []io.Closer
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	for range 3 {
		c, err := mg.s.ProbeDial(t.Context())
		if err != nil {
			t.Fatalf("ProbeDial under the cap: %v", err)
		}
		conns = append(conns, c)
	}
	_, err := mg.s.ProbeDial(t.Context())
	if !errors.Is(err, auth.ErrSessionLimit) || !errors.Is(err, mailstore.ErrUnavailable) ||
		errors.Is(err, mailstore.ErrConnLimit) || errors.Is(err, auth.ErrRejected) {
		t.Fatalf("ProbeDial past the cap = %v, want an inferred session limit: unavailable, not ErrConnLimit or ErrRejected", err)
	}
	if st := mg.state(t); st.Required || st.Retrying {
		t.Errorf("State = %+v, want ok: three sessions with the same password are logged in", st)
	}
}

// TestStorePoolGrowthAtTheSessionCapShrinksThePoolInMemory checks that a
// refusal only inferred to be the session cap caps the pool at what it
// holds, so it stops dialing past the table, without being a stated
// connection limit, and that the call whose dial was refused waits for one
// of the pool's connections rather than fail.
func TestStorePoolGrowthAtTheSessionCapShrinksThePoolInMemory(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", MaxConns: 2, LimitError: bareNO, Logins: &logins,
	})
	mg := newManaged(t, ca, ep, "pw", Options{PoolSize: 4})
	var held []*conn
	for range 2 {
		c, err := mg.s.borrow(t.Context(), "", false)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	// The third call's dial is refused; it then waits for a connection.
	got := make(chan error, 1)
	go func() {
		c, err := mg.s.borrow(t.Context(), "", false)
		if err == nil {
			mg.s.release(c)
		}
		got <- err
	}()
	waitFor(t, func() bool { return logins.Load() == 3 })
	select {
	case err := <-got:
		t.Fatalf("third borrow = %v after its dial was refused, want it to wait for a connection", err)
	case <-time.After(200 * time.Millisecond):
	}
	mg.s.release(held[0])
	if err := <-got; err != nil {
		t.Errorf("third borrow once a connection came back = %v, want it served", err)
	}
	mg.s.release(held[1])
	// Two at the start and the refused one. The first connection back went
	// to the waiting call, not to a password check, which never runs while
	// a call waits.
	if n := logins.Load(); n != 3 {
		t.Errorf("logins = %d, want 3: the pool stopped dialing past the table", n)
	}
	if n := mg.s.PoolSize(); n != 2 {
		t.Errorf("pool size = %d, want 2, what the pool held when the table refused it", n)
	}
	if st := mg.state(t); st.Required || st.Retrying {
		t.Errorf("State = %+v, want ok", st)
	}
}

// TestStoreConcurrentCallersSendOneRetry checks that, once the backoff has
// passed, only one of many concurrent calls logs in.
func TestStoreConcurrentCallersSendOneRetry(t *testing.T) {
	t.Parallel()
	var (
		logins atomic.Int32
		refuse atomic.Bool
	)
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", Logins: &logins,
		Refuse: func() error {
			if refuse.Load() {
				return bareNO
			}
			return nil
		},
	})
	mg := newManaged(t, ca, ep, "pw", Options{})
	if _, err := mg.s.ListFolders(t.Context()); err != nil {
		t.Fatal(err)
	}
	mg.dropPooled(t)
	refuse.Store(true)
	if _, err := mg.s.ListFolders(t.Context()); !errors.Is(err, auth.ErrRetrying) {
		t.Fatalf("ListFolders = %v, want retrying", err)
	}
	mg.clock.advance(2 * time.Minute)
	before := logins.Load()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := mg.s.ListFolders(t.Context()); err == nil {
				t.Error("ListFolders succeeded against a refusing server")
			}
		})
	}
	wg.Wait()
	if n := logins.Load() - before; n != 1 {
		t.Errorf("logins = %d, want 1: one retry per window", n)
	}
}

// busyDay runs a day of steady load on mg's store at a full table: each
// minute the two working connections in held come back and are borrowed
// again, as calls finish and start, and background work wants a third.
func busyDay(t *testing.T, mg managed, held []*conn) {
	t.Helper()
	for range 24 * 60 {
		for i, c := range held {
			mg.s.release(c)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			next, err := mg.s.borrow(ctx, "", false)
			cancel()
			if err != nil {
				t.Fatalf("borrowing a working connection back = %v", err)
			}
			held[i] = next
		}
		if c, err := mg.s.borrowAs(t.Context(), "", false, true); err == nil {
			mg.s.release(c)
		} else if !errors.Is(err, mailstore.ErrBusy) {
			t.Fatalf("background borrow = %v, want ErrBusy", err)
		}
		mg.clock.advance(time.Minute)
	}
}

// loginsInABusyDay bounds the logins of busyDay at a full table: a check
// of the password on a freed seat each 30 minutes, which gets in, and the
// refused growth probes, which back off.
const loginsInABusyDay = 2*24 + refusalsInADay + 2

// TestStoreAtAFullSessionTableDoesNotParkAWorkingPassword covers a server
// whose session table is full, with the account's own sessions and other
// mail clients' seats, so the pool, three over what fits, keeps trying to
// grow and every dial past the table is refused with a bare NO. The pool
// must stop dialing past it, and the password, which works, must never
// park, however long the load lasts.
func TestStoreAtAFullSessionTableDoesNotParkAWorkingPassword(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", MaxConns: 2, LimitError: bareNO, Logins: &logins,
	})
	mg := newManaged(t, ca, ep, "pw", Options{PoolSize: 5})
	var held []*conn
	for range 2 {
		c, err := mg.s.borrow(t.Context(), "", false)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	t.Cleanup(func() {
		for _, c := range held {
			mg.s.release(c)
		}
	})
	busyDay(t, mg, held)
	if st := mg.state(t); st.Required || st.Retrying {
		t.Fatalf("State = %+v, want ok: the password works", st)
	}
	if n := logins.Load() - 2; n > loginsInABusyDay {
		t.Errorf("logins = %d, want at most %d: the pool stops dialing past the table, but for checks and backed-off probes", n, loginsInABusyDay)
	}
}

// TestStoreWatchAtAFullSessionTableMakesRoom covers a watch reconnecting
// to a table full of the pool's own sessions: its refusal is only inferred
// to be the limit, so the pool gives up a seat without recording a limit,
// the watch gets in once the pool's connection comes back, and nothing
// parks, however often the watch reconnects over a day.
func TestStoreWatchAtAFullSessionTableMakesRoom(t *testing.T) {
	t.Parallel()
	ca := tlstest.New(t)
	conns := new(atomic.Int32)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", MaxConns: 2, LimitError: bareNO, Conns: conns,
	})
	limited := 0
	mg := newManaged(t, ca, ep, "pw", Options{PoolSize: 4, OnConnLimit: func(int) { limited++ }})
	var held []*conn
	for range 2 {
		c, err := mg.s.borrow(t.Context(), "", false)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	_, err := mg.s.OpenWatch(t.Context(), "INBOX")
	if !errors.Is(err, auth.ErrSessionLimit) || errors.Is(err, auth.ErrRejected) {
		t.Fatalf("OpenWatch at a full table = %v, want an inferred session limit", err)
	}
	// The pool's calls finish; one of its connections is over the cap
	// now, and logs out as it comes back.
	for _, c := range held {
		mg.s.release(c)
	}
	for range 24 * 60 {
		// The server stops counting a session once its connection has
		// closed, which can trail the client's LOGOUT.
		waitFor(t, func() bool { return conns.Load() < 2 })
		w, err := mg.s.OpenWatch(t.Context(), "INBOX")
		if err != nil {
			t.Fatalf("OpenWatch after the pool made room = %v", err)
		}
		_ = w.Close()
		mg.clock.advance(time.Minute)
	}
	if st := mg.state(t); st.Required || st.Retrying {
		t.Errorf("State = %+v, want ok", st)
	}
	if limited != 0 {
		t.Errorf("OnConnLimit ran %d times, want 0: an inferred limit is not recorded", limited)
	}
}

// TestPoolSoftCapLeavesTheStatedCapAndRecovers checks that a soft cap
// never changes the cap stated limits are recorded from, and that logins
// that get in raise it until it lapses.
func TestPoolSoftCapLeavesTheStatedCapAndRecovers(t *testing.T) {
	t.Parallel()
	p := newTestPool(5, &fakeDialer{}, &testClock{}, time.Minute)
	var held []*fakeConn
	for range 3 {
		c, err := p.get(t.Context(), "", false)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	// A fourth dial was refused: open counts it while the pool caps.
	p.mu.Lock()
	p.open++
	p.dialing++
	p.mu.Unlock()
	if n, _ := p.softCap(false, false); n != 3 {
		t.Fatalf("soft cap = %d, want 3, what the pool held", n)
	}
	p.mu.Lock()
	p.open--
	p.dialing--
	p.mu.Unlock()
	if p.roomForDial() {
		t.Error("roomForDial = true at the soft cap, want false")
	}
	if n := p.size(); n != 3 {
		t.Errorf("size = %d, want 3", n)
	}
	// A stated limit met later is recorded from the stated cap, not the
	// soft one.
	if n := p.shrink(); n != 4 {
		t.Errorf("shrink = %d, want 4: the stated cap was 5", n)
	}
	// A login that only replaces a connection shows no new seat.
	p.loginSucceeded()
	if n := p.size(); n != 3 {
		t.Errorf("size after a login that showed no new seat = %d, want 3", n)
	}
	// One that leaves the account holding a seat more does.
	p.holdOutside()
	p.loginSucceeded()
	p.releaseOutside()
	if n := p.size(); n != 4 {
		t.Errorf("size after a login got in = %d, want 4: the soft cap reached the stated one and lapsed", n)
	}
	p.mu.Lock()
	on := p.softOn
	p.mu.Unlock()
	if on {
		t.Error("soft cap still on, want lifted")
	}
	for _, c := range held {
		p.put(c)
	}
}

// waitFor polls cond until it holds, failing the test after 10 seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 10s")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestStoreBurstAtAFullSessionTableSendsOneLogin covers several calls that
// all need a new connection at once while the table is full: their dials
// queue behind the login gate, and once the first is refused, the rest
// send no login. Then a call a minute for a day must never park the
// working password.
func TestStoreBurstAtAFullSessionTableSendsOneLogin(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", MaxConns: 2, LimitError: bareNO, Logins: &logins,
	})
	mg := newManaged(t, ca, ep, "pw", Options{PoolSize: 5})
	var held []*conn
	for range 2 {
		c, err := mg.s.borrow(t.Context(), "", false)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	t.Cleanup(func() {
		for _, c := range held {
			mg.s.release(c)
		}
	})
	// Eight calls want a connection at once. Each waits up to two seconds,
	// long past a dial, for one to come back.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if c, err := mg.s.borrow(ctx, "", false); err == nil {
				mg.s.release(c)
			}
		})
	}
	wg.Wait()
	if n := logins.Load() - 2; n != 1 {
		t.Errorf("logins the burst sent = %d, want 1", n)
	}
	// A busy day follows. The soft cap lapses on the store's clock, the
	// test's.
	busyDay(t, mg, held)
	if st := mg.state(t); st.Required || st.Retrying {
		t.Fatalf("State = %+v, want ok: the password works", st)
	}
	if n := logins.Load() - 2; n > loginsInABusyDay+1 {
		t.Errorf("logins over the day = %d, want at most %d", n, loginsInABusyDay+1)
	}
}

// TestPoolSoftCapLapses checks that a soft cap lapses softLapse after it
// was set, so seats other clients gave up are found again.
func TestPoolSoftCapLapses(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)}
	p := newTestPool(5, &fakeDialer{}, clock, time.Hour)
	c, err := p.get(t.Context(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.put(c)
	p.mu.Lock()
	p.open++
	p.dialing++
	p.mu.Unlock()
	p.softCap(false, false)
	p.mu.Lock()
	p.open--
	p.dialing--
	p.mu.Unlock()
	if n := p.size(); n != 1 {
		t.Fatalf("size = %d, want 1", n)
	}
	clock.advance(softLapse - time.Second)
	if n := p.size(); n != 1 {
		t.Errorf("size before the lapse = %d, want 1", n)
	}
	clock.advance(time.Second)
	if n := p.size(); n != 5 {
		t.Errorf("size after the lapse = %d, want 5", n)
	}
}

// TestPoolLoginWhileAConnectionLogsOutShowsNoSeat checks that a login that
// gets in while another connection is still logging out does not raise a
// soft cap: the seat it took may be the one that connection gave up.
func TestPoolLoginWhileAConnectionLogsOutShowsNoSeat(t *testing.T) {
	t.Parallel()
	p := newTestPool(5, &fakeDialer{}, &testClock{}, time.Hour)
	var held []*fakeConn
	for range 2 {
		c, err := p.get(t.Context(), "", false)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	p.mu.Lock()
	p.open++
	p.dialing++
	p.mu.Unlock()
	p.softCap(false, false)
	p.mu.Lock()
	p.open--
	p.dialing--
	// One held connection starts logging out, and its replacement gets in.
	p.startLogoutLocked()
	p.open++
	p.mu.Unlock()
	p.loginSucceeded()
	if n := p.size(); n != 2 {
		t.Errorf("size = %d, want 2: no new seat was shown", n)
	}
	for _, c := range held {
		p.put(c)
	}
}

// refusalsInADay is the most refused logins a day at a table that stays
// full of the account's own sessions: the first, then one growth probe
// per lapse, the lapse doubling from 30 minutes (30m, 1h, 2h, 4h, 8h).
const refusalsInADay = 6

// TestPoolSoftCapWithNothingHeldAllowsNoDial covers a table full of
// sessions outside the pool, such as watches: the pool held nothing when
// its dial was refused, so it dials nothing more until the cap lapses.
func TestPoolSoftCapWithNothingHeldAllowsNoDial(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)}
	p := newTestPool(5, &fakeDialer{}, clock, time.Hour)
	p.mu.Lock()
	p.open++
	p.dialing++
	p.mu.Unlock()
	p.softCap(false, false)
	p.mu.Lock()
	p.open--
	p.dialing--
	p.mu.Unlock()
	if n := p.size(); n != 0 {
		t.Errorf("size = %d, want 0", n)
	}
	if p.roomForDial() {
		t.Error("roomForDial = true with a cap of 0")
	}
	if _, err := p.tryGet(t.Context(), "", false); !errors.Is(err, mailstore.ErrBusy) {
		t.Errorf("tryGet = %v, want ErrBusy: nothing may dial", err)
	}
	clock.advance(softLapse)
	if p.probeDial() {
		t.Error("probeDial = true with nothing held: the dial is not a growth probe")
	}
}

// TestPoolRefusedProbesBackOff checks that each refused growth probe
// doubles the next lapse, up to maxSoftLapse, and that a probe that gets
// in lifts the cap.
func TestPoolRefusedProbesBackOff(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)}
	p := newTestPool(5, &fakeDialer{}, clock, 100*time.Hour)
	c, err := p.get(t.Context(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.put(c)
	refuse := func(probe bool) {
		p.mu.Lock()
		p.open++
		p.dialing++
		p.mu.Unlock()
		p.softCap(false, probe)
		p.mu.Lock()
		p.open--
		p.dialing--
		p.mu.Unlock()
	}
	refuse(false)
	want := softLapse
	for range 8 {
		clock.advance(want - time.Second)
		if p.probeDial() || p.size() != 1 {
			t.Fatalf("cap lapsed before %v", want)
		}
		clock.advance(time.Second)
		if p.size() != 5 || !p.probeDial() {
			t.Fatalf("after %v: size %d, probe %t, want the cap lapsed and the next dial a probe", want, p.size(), p.probeDial())
		}
		refuse(true)
		want = min(want*2, maxSoftLapse)
	}
	clock.advance(maxSoftLapse)
	// A probe that gets in shows the table had room.
	p.mu.Lock()
	p.open++
	p.loginSucceededLocked()
	p.open--
	on, lapsed := p.softOn, p.lapsed
	p.mu.Unlock()
	if on || lapsed || p.probeDial() {
		t.Errorf("after a probe got in: soft cap on %t, lapsed %t, want both off", on, lapsed)
	}
}

// TestStoreRevokedPasswordUnderAWarmPooledSessionParks covers a password
// changed on the server while a pooled session that logged in with it
// stays warm, as steady work keeps it: the server keeps that session and
// refuses every new login with a bare NO. The pool must not read those
// refusals as its own full table for ever: the account parks, after a
// bounded number of refused logins.
func TestStoreRevokedPasswordUnderAWarmPooledSessionParks(t *testing.T) {
	t.Parallel()
	var (
		logins  atomic.Int32
		revoked atomic.Bool
	)
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", Logins: &logins,
		Refuse: func() error {
			if revoked.Load() {
				return bareNO
			}
			return nil
		},
	})
	mg := newManaged(t, ca, ep, "pw", Options{PoolSize: 5})
	held, err := mg.s.borrow(t.Context(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	revoked.Store(true)
	before := logins.Load()
	parkedAfter := time.Duration(0)
	for minute := range 7 * 24 * 60 {
		if held != nil {
			mg.s.release(held)
			held = nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		if c, err := mg.s.borrow(ctx, "", false); err == nil {
			held = c
		}
		cancel()
		if c, err := mg.s.borrowAs(t.Context(), "", false, true); err == nil {
			mg.s.release(c)
		}
		if st := mg.state(t); st.Required {
			parkedAfter = time.Duration(minute) * time.Minute
			break
		}
		mg.clock.advance(time.Minute)
	}
	if held != nil {
		mg.s.release(held)
	}
	refused := logins.Load() - before
	if parkedAfter == 0 {
		t.Fatalf("never parked in a week, after %d refused logins", refused)
	}
	if refused > 12 {
		t.Errorf("refused logins before parking = %d, want at most 12", refused)
	}
	if parkedAfter > 6*time.Hour {
		t.Errorf("parked after %v, want within 6h", parkedAfter)
	}
}

// TestStoreWithNoSeatFailsFast covers a table full of the account's
// watches: the pool held nothing when its dial was refused, so a call
// that needs a connection fails at once rather than wait out its time.
func TestStoreWithNoSeatFailsFast(t *testing.T) {
	t.Parallel()
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", MaxConns: 1, LimitError: bareNO,
	})
	mg := newManaged(t, ca, ep, "pw", Options{PoolSize: 4})
	w, err := mg.s.OpenWatch(t.Context(), "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if _, err := mg.s.ListFolders(t.Context()); !errors.Is(err, auth.ErrSessionLimit) {
		t.Fatalf("ListFolders at a table of watches = %v, want an inferred session limit", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err = mg.s.ListFolders(ctx)
	if !errors.Is(err, mailstore.ErrUnavailable) || !errors.Is(err, auth.ErrSessionLimit) {
		t.Errorf("ListFolders with no seat = %v, want unavailable for the session limit", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("ListFolders with no seat took %v, want it at once", d)
	}
}

// TestPoolForgetsProbingOnceEmpty checks that a pool that holds nothing
// any more drops its lapsed cap and refused probes, so a later refusal
// starts afresh rather than with a long lapse.
func TestPoolForgetsProbingOnceEmpty(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)}
	p := newTestPool(5, &fakeDialer{}, clock, time.Hour)
	c, err := p.get(t.Context(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.open++
	p.dialing++
	p.mu.Unlock()
	p.softCap(false, true)
	p.mu.Lock()
	p.open--
	p.dialing--
	p.mu.Unlock()
	clock.advance(maxSoftLapse)
	p.discard(c)
	if n := p.size(); n != 5 {
		t.Fatalf("size = %d, want 5", n)
	}
	p.mu.Lock()
	lapsed, refused := p.lapsed, p.refusedProbes
	d := p.lapseLocked()
	p.mu.Unlock()
	if lapsed || refused != 0 || d != softLapse {
		t.Errorf("lapsed %t, refused probes %d, next lapse %v, want none and %v", lapsed, refused, d, softLapse)
	}
}

// fullTable returns a capped store at a 2-session table: both seats held
// by the pool, and one refused dial past them.
func fullTable(t *testing.T, logins *atomic.Int32) (managed, []*conn) {
	t.Helper()
	mg, held, _ := fullTableCounted(t, logins)
	return mg, held
}

// fullTableCounted is fullTable, with the server's count of the user's
// logged-in sessions.
func fullTableCounted(t *testing.T, logins *atomic.Int32) (managed, []*conn, *atomic.Int32) {
	t.Helper()
	conns := new(atomic.Int32)
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: "host@example.test", Password: "pw", MaxConns: 2, LimitError: bareNO, Logins: logins, Conns: conns,
	})
	mg := newManaged(t, ca, ep, "pw", Options{PoolSize: 4})
	var held []*conn
	for range 2 {
		c, err := mg.s.borrow(t.Context(), "", false)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	if _, err := mg.s.borrowAs(t.Context(), "", false, true); !errors.Is(err, mailstore.ErrBusy) {
		t.Fatalf("background borrow past the table = %v, want ErrBusy", err)
	}
	if n := mg.s.PoolSize(); n != 2 {
		t.Fatalf("pool size = %d, want capped at 2", n)
	}
	return mg, held, conns
}

// TestStoreSeatCheckHoldsTheGateWhileTheSeatIsFree starts a watch the
// moment a check has logged its connection out, while the seat is free:
// the watch must wait, and the check get the seat, or a working password's
// check would be refused and counted.
func TestStoreSeatCheckHoldsTheGateWhileTheSeatIsFree(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	mg, held, conns := fullTableCounted(t, &logins)
	mg.s.seatSettle = 300 * time.Millisecond
	mg.s.release(held[0]) // the check runs, as its time has come
	waitFor(t, func() bool { return conns.Load() < 2 })
	before := logins.Load()
	w, err := mg.s.OpenWatch(t.Context(), "INBOX")
	// Both logins, the check's and the watch's, have reached the server
	// before the watch, if it got in, gives its seat back.
	waitFor(t, func() bool { return logins.Load()-before == 2 })
	if err == nil {
		t.Error("the watch got in while the check held the seat it freed")
		_ = w.Close()
	}
	if st := mg.state(t); st.Required || st.Retrying {
		t.Errorf("State = %+v, want ok: the check got the seat it freed", st)
	}
	mg.s.release(held[1])
}

// TestStoreSeatCheckIsOneStep checks that a password check on a freed
// seat logs out and logs in again with no other dial of the store between:
// a watch dialing at the same moment cannot take the seat and make the
// working password's check fail.
func TestStoreSeatCheckIsOneStep(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	mg, held := fullTable(t, &logins)
	for range 10 {
		watched := make(chan struct{})
		go func() {
			defer close(watched)
			if w, err := mg.s.OpenWatch(t.Context(), "INBOX"); err == nil {
				_ = w.Close()
			}
		}()
		// Both connections come back; the first runs the check, as its
		// time has come, while the watch dials.
		for _, c := range held {
			mg.s.release(c)
		}
		held = held[:0]
		<-watched
		for range 2 {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			if c, err := mg.s.borrow(ctx, "", false); err == nil {
				held = append(held, c)
			}
			cancel()
		}
		if st := mg.state(t); st.Required || st.Retrying {
			t.Fatalf("State = %+v, want ok: the check runs on a seat no one else can take", st)
		}
		mg.clock.advance(verifyEvery)
	}
	for _, c := range held {
		mg.s.release(c)
	}
}

// TestStoreSeatCheckWaitsForTheRetryWindow checks that a check that may
// send no login, as while IMAP waits for its next retry window, keeps the
// connection it would have logged out.
func TestStoreSeatCheckWaitsForTheRetryWindow(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	mg, held := fullTable(t, &logins)
	// The streak runs out and IMAP retries.
	for range 2 {
		c, err := mg.m.Credentials(t.Context(), "host")
		if err != nil {
			t.Fatal(err)
		}
		_ = mg.m.Rejected("host", c)
	}
	if st := mg.state(t); !st.Retrying {
		t.Fatalf("State = %+v, want retrying", st)
	}
	before := logins.Load()
	mg.s.release(held[0])
	waitFor(t, func() bool { return mg.s.OpenConns() == 2 && mg.s.pool.idleCount() == 1 })
	if n := logins.Load() - before; n != 0 {
		t.Errorf("the check sent %d logins with IMAP's window closed, want 0", n)
	}
	mg.s.release(held[1])
}

// TestStoreCloseStopsASeatCheck closes the store while a password check
// waits for its freed seat to settle: Close must not wait out the check,
// and the check must send no login after Close.
func TestStoreCloseStopsASeatCheck(t *testing.T) {
	t.Parallel()
	var logins atomic.Int32
	mg, held, conns := fullTableCounted(t, &logins)
	mg.s.seatSettle = 3 * time.Second
	mg.s.release(held[0]) // the check runs, as its time has come
	waitFor(t, func() bool { return conns.Load() < 2 })
	mg.s.release(held[1])
	before := logins.Load()
	start := time.Now()
	_ = mg.s.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Close took %v while a check settled, want it to stop the check", d)
	}
	time.Sleep(3500 * time.Millisecond) // past the settle the check would have waited out
	if n := logins.Load() - before; n != 0 {
		t.Errorf("%d logins after Close, want 0", n)
	}
}
