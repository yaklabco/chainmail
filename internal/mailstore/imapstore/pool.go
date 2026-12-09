package imapstore

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/yaklabco/chainmail/internal/auth"
	"github.com/yaklabco/chainmail/internal/mailstore"
)

// errPoolClosed is returned by get once the store has closed.
var errPoolClosed = errors.New("the account's connections are closed")

// pooled is what the pool needs from a connection.
type pooled interface {
	Selected() string
	Writable() bool
	Dead() bool
	Noop(ctx context.Context) error
	Close() error
}

type poolOptions struct {
	size       int
	noopAfter  time.Duration
	idleLogout time.Duration
	now        func() time.Time
}

type idleConn[C pooled] struct {
	c     C
	since time.Time
	timer *time.Timer
}

// pool holds up to max connections to one account.
type pool[C pooled] struct {
	dial func(context.Context) (C, error)
	opts poolOptions

	mu  sync.Mutex
	max int
	// soft, while softOn, caps the pool below max, at zero or more: the
	// server refused a login while the pool held soft connections, a limit
	// inferred from the account's open sessions rather than stated by the
	// server (auth.ErrSessionLimit). It never changes max, from which
	// stated limits are recorded. softSeats is how many seats the account
	// held when it was set. A login that gets in and leaves the account
	// holding more seats than that raises it by one, and it lifts once it
	// reaches max, so the pool grows back as seats are shown to be free.
	//
	// It also lapses at softUntil, so seats other clients gave up are
	// found again. After a lapse, lapsed marks the pool's next dial a
	// growth probe while the pool holds connections that logged in: the
	// table may still be full of them, so its refusal is the table, not
	// the password, and is counted nowhere (probeDial). Each refused probe
	// doubles the next lapse, from softLapse up to maxSoftLapse, and a
	// login that shows a seat starts it over.
	soft          int
	softOn        bool
	softSeats     int
	softUntil     time.Time
	lapsed        bool
	refusedProbes int
	// While a soft cap is on or lapsed, now and then, at verifyAt, a
	// connection coming back is used to check the password (claimCheck):
	// the store logs it out and logs in again into its seat, in one step
	// under the login gate (Store.checkSeat). The seat is known to be
	// free, so the check shows whether the password still works, which a
	// growth probe's refusal cannot.
	verifyAt time.Time
	open     int // connections dialing, borrowed or idle
	// dialing counts the connections in open that are still logging in.
	dialing int
	// closing are connections taken off open that are still logging out.
	// They no longer count against max, but the server still holds their
	// slots, so openCount reports them.
	closing int
	// outside are connections dialed outside the pool, such as watch
	// connections, that hold a slot on the server. They do not count
	// against max, but openCount and peak count them.
	outside int
	// peak is the most of open, closing and outside since the last
	// resetConnPeak. Only a dial raises the sum: a logout moves a
	// connection from open to closing.
	peak int
	// waiting counts foreground calls blocked in get for a connection.
	// Background work (tryGet) takes nothing while one waits, so a
	// connection that comes back goes to the waiter.
	waiting int
	idle    []*idleConn[C]
	wake    chan struct{}
	closed  bool
}

func newPool[C pooled](dial func(context.Context) (C, error), opts poolOptions) *pool[C] {
	return &pool[C]{dial: dial, opts: opts, max: opts.size, wake: make(chan struct{})}
}

// get borrows a connection, preferring an idle one with folder open in a
// mode that will do: read-write when writable, either mode otherwise. It
// dials when the pool has room and waits otherwise, counted in waiting
// while it does. The caller hands it back with put, or with discard when it
// broke.
func (p *pool[C]) get(ctx context.Context, folder string, writable bool) (C, error) {
	return p.take(ctx, folder, writable, false)
}

// tryGet is get for background work. It never waits: it takes an idle
// connection, or dials when the pool has room, only while no foreground
// call waits in get, and otherwise fails at once with mailstore.ErrBusy.
func (p *pool[C]) tryGet(ctx context.Context, folder string, writable bool) (C, error) {
	return p.take(ctx, folder, writable, true)
}

// take is get, or tryGet when background is set.
func (p *pool[C]) take(ctx context.Context, folder string, writable, background bool) (C, error) {
	var zero C
	waited := false
	for {
		p.mu.Lock()
		if waited {
			p.waiting--
			waited = false
		}
		if p.closed {
			p.mu.Unlock()
			return zero, errPoolClosed
		}
		// One cap for the whole pass, so a lapse between two reads of it
		// cannot wake no one.
		limit := p.capLocked()
		// A connection put or discard frees goes to a waiting foreground
		// call: background work takes nothing until no one waits, even
		// in the moment before the woken waiter takes the lock.
		if !background || p.waiting == 0 {
			if e := p.takeIdleLocked(folder, writable); e != nil {
				p.mu.Unlock()
				if p.opts.now().Sub(e.since) > p.opts.noopAfter {
					if err := e.c.Noop(ctx); err != nil {
						p.discard(e.c)
						if ctx.Err() != nil {
							return zero, ctx.Err()
						}
						continue
					}
				}
				return e.c, nil
			}
			if p.open < limit {
				p.open++
				p.dialing++
				p.peak = max(p.peak, p.slotsLocked())
				p.mu.Unlock()
				c, err := p.dial(ctx)
				p.mu.Lock()
				p.dialing--
				if err != nil {
					p.open--
					p.broadcastLocked()
					// The cap fell while this dial waited to log in, or
					// the server's table refused it while the pool holds
					// connections: wait for one of them, as if there had
					// been no room, or tell background work the pool is
					// busy. A refusal with nothing open is the caller's.
					if errors.Is(err, errNoSeat) || (errors.Is(err, auth.ErrSessionLimit) && p.open > 0) {
						p.mu.Unlock()
						if background {
							return zero, mailstore.ErrBusy
						}
						continue
					}
					p.mu.Unlock()
					return zero, err
				}
				p.loginSucceededLocked()
				p.mu.Unlock()
				return c, nil
			}
		}
		if background {
			p.mu.Unlock()
			return zero, mailstore.ErrBusy
		}
		if p.open == 0 && limit == 0 {
			// Nothing is open to come back, and the cap allows no dial:
			// waiting would only run out the caller's time.
			p.mu.Unlock()
			return zero, errTableFull
		}
		p.waiting++
		waited = true
		wake := p.wake
		p.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			p.mu.Lock()
			p.waiting--
			p.mu.Unlock()
			return zero, ctx.Err()
		}
	}
}

// takeIdleLocked removes and returns the idle connection to reuse: one with
// folder open in a mode that will do if there is one, else the most
// recently returned.
func (p *pool[C]) takeIdleLocked(folder string, writable bool) *idleConn[C] {
	for len(p.idle) > 0 {
		i := slices.IndexFunc(p.idle, func(e *idleConn[C]) bool {
			return folder != "" && e.c.Selected() == folder && (e.c.Writable() || !writable)
		})
		if i < 0 {
			i = len(p.idle) - 1
		}
		e := p.idle[i]
		p.idle = slices.Delete(p.idle, i, i+1)
		if e.timer.Stop() {
			return e
		}
		// The idle timer fired and expire owns this connection now.
	}
	return nil
}

// put returns a borrowed connection.
func (p *pool[C]) put(c C) {
	if c.Dead() {
		p.discard(c)
		return
	}
	p.mu.Lock()
	if p.closed || p.open > p.capLocked() {
		p.startLogoutLocked()
		p.mu.Unlock()
		p.logout(c) // the pool closed or shrank
		return
	}
	e := &idleConn[C]{c: c, since: p.opts.now()}
	e.timer = time.AfterFunc(p.opts.idleLogout, func() { p.expire(e) })
	p.idle = append(p.idle, e)
	p.broadcastLocked()
	p.mu.Unlock()
}

// discard drops a borrowed connection that broke.
func (p *pool[C]) discard(c C) {
	p.mu.Lock()
	p.startLogoutLocked()
	p.mu.Unlock()
	p.logout(c) // a broken connection's LOGOUT fails fast
}

// expire logs out a connection that sat idle for idleLogout.
func (p *pool[C]) expire(e *idleConn[C]) {
	p.mu.Lock()
	if i := slices.Index(p.idle, e); i >= 0 {
		p.idle = slices.Delete(p.idle, i, i+1)
	}
	p.startLogoutLocked()
	p.mu.Unlock()
	p.logout(e.c) // idle cleanup
}

// shrink lowers the cap by one, never below one, and returns the new cap. A
// server that refused a connection for being over its limit keeps the lower
// cap until the store is rebuilt.
func (p *pool[C]) shrink() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.max > 1 {
		p.max--
	}
	return p.max
}

// softLapse is how long a soft cap first lasts after it was set, and
// maxSoftLapse the longest refused growth probes stretch it to.
// verifyEvery is how often a capped pool frees a seat to check the
// password on.
const (
	softLapse    = 30 * time.Minute
	maxSoftLapse = 16 * time.Hour
	verifyEvery  = 30 * time.Minute
	// checkAgain is how soon a check that could send no login runs again.
	checkAgain = time.Minute
)

// claimCheck reports whether a borrowed connection coming back should be
// used to check the password on its seat (Store.checkSeat): the pool is
// capped or probing, and the time has come. A claim sets the next time.
// The connection stays counted in open until the check puts it, or its
// replacement, back (put) or gives its slot up (forget).
//
// No check is claimed while a foreground call waits for a connection, which
// should get this one at once, or while the pool is over its cap, when the
// connection is to log out anyway.
func (p *pool[C]) claimCheck() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || (!p.softOn && !p.lapsed) || p.opts.now().Before(p.verifyAt) ||
		p.waiting > 0 || p.open > p.capLocked() {
		return false
	}
	p.verifyAt = p.opts.now().Add(verifyEvery)
	return true
}

// unclaimCheck lets a check that sent no login, such as while IMAP waits
// for a retry window, run again soon rather than verifyEvery on.
func (p *pool[C]) unclaimCheck() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verifyAt = p.opts.now().Add(checkAgain)
}

// isClosed reports whether the pool has closed.
func (p *pool[C]) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// forget gives up the slot of a borrowed connection that has already
// logged out, such as one a failed check of the password closed.
func (p *pool[C]) forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open--
	p.broadcastLocked()
}

// capLocked is how many connections the pool may hold: max, or the soft
// cap below it, until it lapses. p.mu must be held.
func (p *pool[C]) capLocked() int {
	if p.softOn && !p.opts.now().Before(p.softUntil) {
		p.softOn = false
		p.lapsed = true
		p.broadcastLocked()
	}
	if !p.softOn && p.lapsed && p.open-p.dialing == 0 {
		// Nothing left the table might be full of: start afresh.
		p.liftSoftLocked()
	}
	if p.softOn {
		return min(p.max, p.soft)
	}
	return p.max
}

// liftSoftLocked ends a soft cap and any growth probing. p.mu must be held.
func (p *pool[C]) liftSoftLocked() {
	p.softOn = false
	p.lapsed = false
	p.refusedProbes = 0
	p.verifyAt = time.Time{}
	p.broadcastLocked()
}

// seatsLocked counts the seats the account holds on the server through
// this store: pooled connections that have logged in, and connections
// outside the pool. Connections still dialing or logging out are left
// out: neither tells whether a seat is free. p.mu must be held.
func (p *pool[C]) seatsLocked() int { return p.open - p.dialing + p.outside }

// softCap caps the pool at the connections it holds that have logged in
// (inferred refusal of a pooled dial), or at one fewer, to make room for a
// connection dialed outside it (outside), and takes idle connections off
// the pool down to the cap, for the caller to log out, as yieldSlot does.
// A pool that holds none is capped at none: its next dial waits for the
// lapse. probe says the refused dial was a growth probe, which stretches
// the next lapse. It never changes max.
func (p *pool[C]) softCap(outside, probe bool) (n int, retire []C) {
	p.mu.Lock()
	defer p.mu.Unlock()
	established := p.open - p.dialing
	seats := p.seatsLocked()
	if outside {
		if established == 0 {
			return p.capLocked(), nil // nothing of the pool's to give up
		}
		established--
		seats-- // the refused connection still counts as outside
	}
	if probe {
		p.refusedProbes++
	}
	if established == 0 {
		p.refusedProbes = 0
	}
	p.softOn = true
	p.lapsed = false
	p.soft = min(p.max, established)
	p.softSeats = seats
	p.softUntil = p.opts.now().Add(p.lapseLocked())
	for p.open-p.dialing > p.soft && len(p.idle) > 0 {
		e := p.idle[0] // the oldest
		p.idle = p.idle[1:]
		if !e.timer.Stop() {
			continue // the idle timer fired and expire owns this connection now
		}
		p.startLogoutLocked()
		retire = append(retire, e.c)
	}
	return p.soft, retire
}

// loginSucceeded raises a soft cap by one when a login of the account
// that got in leaves it holding more seats than when the cap was set, so a
// seat shown free is a seat the pool may use, and lifts the cap once it
// reaches max. A login that only replaces a connection that closed shows
// no new seat, and changes nothing.
func (p *pool[C]) loginSucceeded() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loginSucceededLocked()
}

// loginSucceededLocked is loginSucceeded with p.mu held.
func (p *pool[C]) loginSucceededLocked() {
	p.capLocked() // a cap past its time has lapsed
	if !p.softOn {
		if p.lapsed && p.seatsLocked() > p.softSeats {
			// A dial past the lapsed cap got in: the table had room.
			p.liftSoftLocked()
		}
		return
	}
	seats := p.seatsLocked()
	if seats <= p.softSeats {
		return
	}
	p.softSeats = seats
	p.refusedProbes = 0
	if p.soft++; p.soft >= p.max {
		p.liftSoftLocked()
	}
	p.broadcastLocked()
}

// lapseLocked is how long a soft cap set now lasts: softLapse, doubled
// for each growth probe refused since a login last showed a seat, up to
// maxSoftLapse. p.mu must be held.
func (p *pool[C]) lapseLocked() time.Duration {
	d := softLapse
	for range p.refusedProbes {
		if d *= 2; d >= maxSoftLapse {
			return maxSoftLapse
		}
	}
	return d
}

// roomForDial reports whether a pooled dial about to log in still has a
// seat under the soft cap. A dial counted before a refusal lowered the cap
// waits behind the login gate; once there, it sends nothing if the cap has
// no room left.
func (p *pool[C]) roomForDial() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.softOn || p.open-p.dialing < min(p.max, p.soft)
}

// probeDial reports whether a pooled dial about to log in is a growth
// probe: the soft cap lapsed while the pool holds connections that logged
// in, so the dial may meet a table full of them.
func (p *pool[C]) probeDial() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.softOn && p.lapsed && p.open-p.dialing > 0
}

// yieldSlot makes room for a connection dialed outside the pool that the
// server refused for being over its limit, by at most one slot. A pool
// that holds no open connection changes nothing: shrinking it frees no
// slot, and the refusal is someone else's, such as sessions the server
// still counts from before a restart. A pool at its cap steps the cap down
// by one, never below one, and reports atCap, so the caller may record the
// limit. A pool below its cap keeps the cap. Either way idle connections
// are taken off the pool until one slot is free, never the last one, and
// returned counted as closing, for the caller to log out.
func (p *pool[C]) yieldSlot() (n int, retire []C, atCap bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open == 0 {
		return p.max, nil, false
	}
	atCap = p.open >= p.max
	target := max(1, p.open-1)
	if atCap {
		p.max = max(1, p.max-1)
		target = p.max
	}
	if p.softOn {
		// Dials still logging in hold no seat to give up.
		p.soft = max(0, min(p.soft, p.open-p.dialing-1))
		if p.soft == 0 {
			p.refusedProbes = 0
			p.softUntil = p.opts.now().Add(softLapse)
		}
	}
	for p.open > target && len(p.idle) > 0 {
		e := p.idle[0] // the oldest
		p.idle = p.idle[1:]
		if !e.timer.Stop() {
			continue // the idle timer fired and expire owns this connection now
		}
		p.startLogoutLocked()
		retire = append(retire, e.c)
	}
	return p.max, retire, atCap
}

// openCount returns how many connections hold a slot on the server:
// dialing, borrowed, idle or still logging out, and those outside the pool.
func (p *pool[C]) openCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.slotsLocked()
}

// slotsLocked is openCount with p.mu held.
func (p *pool[C]) slotsLocked() int { return p.open + p.closing + p.outside }

// holdOutside counts a connection dialed outside the pool, from the start
// of its dial, toward openCount and the peak. releaseOutside ends it, once
// the connection has logged out or failed to dial.
func (p *pool[C]) holdOutside() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outside++
	p.peak = max(p.peak, p.slotsLocked())
}

// releaseOutside ends a holdOutside.
func (p *pool[C]) releaseOutside() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outside--
}

// resetConnPeak starts a new peak from the connections holding a slot now,
// those outside the pool included.
func (p *pool[C]) resetConnPeak() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.peak = p.slotsLocked()
}

// connPeak returns the most connections that held a slot at once since the
// last resetConnPeak, or since the pool was made: dialing, borrowed, idle or
// still logging out, and those outside the pool. Connections that have closed since still count.
func (p *pool[C]) connPeak() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peak
}

// startLogoutLocked moves a connection about to be logged out from open to
// closing, which frees its place in the pool. p.mu must be held.
func (p *pool[C]) startLogoutLocked() {
	p.open--
	p.closing++
	p.broadcastLocked()
}

// logout logs c out, which startLogoutLocked counted as closing. A failed
// LOGOUT still ends the connection, so its outcome changes nothing.
func (p *pool[C]) logout(c C) {
	_ = c.Close()
	p.loggedOut()
}

// loggedOut records that a closing connection finished logging out.
func (p *pool[C]) loggedOut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closing--
}

// size returns the cap: the most connections open at once.
func (p *pool[C]) size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.capLocked()
}

// close logs out every idle connection in parallel and refuses new borrows.
// Connections still borrowed are logged out when they come back.
func (p *pool[C]) close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	var mine []C
	for _, e := range p.idle {
		if e.timer.Stop() {
			mine = append(mine, e.c)
			p.open--
			p.closing++
		}
	}
	p.idle = nil
	p.broadcastLocked()
	p.mu.Unlock()
	errs := make([]error, len(mine))
	var wg sync.WaitGroup
	for i, c := range mine {
		wg.Go(func() {
			errs[i] = c.Close()
			p.loggedOut()
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (p *pool[C]) broadcastLocked() {
	close(p.wake)
	p.wake = make(chan struct{})
}

// idleCount returns how many connections sit idle in the pool.
func (p *pool[C]) idleCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle)
}
