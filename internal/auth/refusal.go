package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yaklabco/chainmail/internal/provider"
)

var (
	// ErrRetrying means a server refused a secret that had logged in
	// before, and chainmail is waiting to try it once more rather than
	// parking the account. It is temporary: callers report the account
	// unavailable. Errors that match it are *RetryError values.
	ErrRetrying = errors.New("the server refused a login that worked before; retrying later")
	// ErrSessionLimit means a server refused an IMAP login while sessions
	// that logged in with the same secret were still open. That reads as a
	// limit on concurrent sessions, not a bad secret. It is inferred, not
	// stated by the server, so callers record no connection limit for it,
	// though a pool may hold off growing while it lasts.
	ErrSessionLimit = errors.New("login refused while other sessions with the same credentials are open")
)

// Protocol says what a login is for. Each protocol a caller reports on
// keeps its own retry state, so a success on one never ends a retry on
// another, and each is bounded on its own.
type Protocol int

// The protocols credentials are issued for.
const (
	// ProtocolIMAP is mail reading, which reports how its logins went.
	ProtocolIMAP Protocol = iota
	// ProtocolSMTP is mail sending, which reports how its logins went.
	ProtocolSMTP
	// ProtocolHTTP is calendar requests. They never report how a login
	// went, since an endpoint may answer without checking credentials, so
	// they never take a retry window and never prove a secret.
	ProtocolHTTP
)

// numProtocols counts the protocols with retry state, IMAP and SMTP. HTTP
// has none, and would index past it.
const numProtocols = int(ProtocolHTTP)

func (p Protocol) String() string {
	switch p {
	case ProtocolIMAP:
		return "imap"
	case ProtocolSMTP:
		return "smtp"
	case ProtocolHTTP:
		return "http"
	default:
		return "unknown"
	}
}

// retryBackoff is how long a retrying protocol waits before each login it
// lets through. Each refusal moves one step on, and the last step repeats.
var retryBackoff = [...]time.Duration{2 * time.Minute, 10 * time.Minute, 30 * time.Minute}

// parkAfter is how many refusals in a row of a proven secret, each with no
// IMAP session of that secret open, park the account. With retryBackoff
// that is about 42 minutes after the first refusal.
const parkAfter = len(retryBackoff) + 1

// parkAfterWindows bounds the logins a retry lets through, whatever else
// is open: the sixth refusal of a retry window parks the account, about
// 2 hours 12 minutes after the retry began. It parks a password changed on
// the server while an older IMAP session of it stays logged in, which no
// refusal with a session open would park otherwise.
const parkAfterWindows = 6

// maxLimitStreak is how many refusals in a row, with no login between
// them, are read as a session limit while IMAP sessions with the same
// secret are open, without holding the account's other logins. Later ones
// start a retry, and count towards parkAfterWindows but not parkAfter.
const maxLimitStreak = 2

// RetryError says when an account whose proven secret was refused tries
// to log in again. It matches ErrRetrying, and ErrSessionLimit when the
// refusal met open IMAP sessions of the secret, never ErrRejected, so
// nothing parks on it.
type RetryError struct {
	Account string
	// At is the earliest the next login may go out.
	At time.Time
	// Limit is set when the refusal met open IMAP sessions of the secret,
	// so it may be the server's session limit.
	Limit bool
}

func (e *RetryError) Error() string {
	return fmt.Sprintf("account %s: %v; next attempt at %s", e.Account, ErrRetrying, e.At.UTC().Format(time.RFC3339))
}

// Unwrap lets errors.Is match ErrRetrying, and ErrSessionLimit when Limit
// is set.
func (e *RetryError) Unwrap() []error {
	if e.Limit {
		return []error{ErrRetrying, ErrSessionLimit}
	}
	return []error{ErrRetrying}
}

// loginState is what the manager knows of logins with an account's
// current secret. It is dropped whenever the account's generation moves,
// so a new secret starts unproven.
type loginState struct {
	// proven is set once an IMAP or SMTP login with the secret got in.
	proven bool
	// verified is when an IMAP login with the secret last got in.
	verified time.Time
	// retry holds each reporting protocol's retry state.
	retry [numProtocols]retryState
}

// retryState is one protocol's run of refusals since its last login that
// got in.
type retryState struct {
	// limitStreak counts refusals read as a session limit.
	limitStreak int
	// step is the retryBackoff step the protocol is at, 1-based. Zero
	// means it is not retrying.
	step int
	// refusals counts refusals that met no open IMAP session of the
	// secret. parkAfter of them park the account.
	refusals int
	// windows counts refusals of logins a retry window let through.
	// parkAfterWindows of them park the account.
	windows int
	// attempt stamps credentials, and moves on each refusal that holds the
	// protocol's logins, so a refusal of a login that went out before that
	// one, such as a concurrent dial, does not move the retry on again.
	attempt uint64
	// retryAt is, while retrying, the earliest the next login may go out.
	retryAt time.Time
}

func (rs *retryState) retrying() bool { return rs.step > 0 }

// retryReport says which protocols are retrying, for State.
type retryReport struct {
	// at is the earliest a retrying protocol may log in again, zero when
	// one already may: its next login, such as the next send, tries again.
	at     time.Time
	detail string
}

// report describes the protocols that are retrying at now, if any.
func (st *loginState) report(now time.Time) (retryReport, bool) {
	var r retryReport
	var parts []string
	open := false
	for i := range st.retry {
		rs := &st.retry[i]
		if !rs.retrying() {
			continue
		}
		name := Protocol(i).label()
		if rs.retryAt.After(now) {
			parts = append(parts, name+" next attempt at "+rs.retryAt.UTC().Format("2006-01-02 15:04:05 MST"))
			if r.at.IsZero() || rs.retryAt.Before(r.at) {
				r.at = rs.retryAt
			}
			continue
		}
		parts = append(parts, name+" tries again at its next login")
		open = true
	}
	if len(parts) == 0 {
		return retryReport{}, false
	}
	if open {
		r.at = time.Time{}
	}
	r.detail = "the server refused a login that worked before; " + strings.Join(parts, "; ")
	return r, true
}

// label is the protocol's name in a state's detail.
func (p Protocol) label() string {
	switch p {
	case ProtocolIMAP:
		return "IMAP"
	case ProtocolSMTP:
		return "SMTP"
	default:
		return "HTTP"
	}
}

// fingerprint identifies the secret creds log in with, so open sessions
// can be counted by secret rather than by generation: setting the same
// password again starts a new generation, but the sessions still open
// with it prove it as well as any. An OAuth2 access token is its own
// secret, so the sessions of a token refreshed since do not count for the
// new one.
type fingerprint [sha256.Size]byte

// fingerprintOf is an HMAC under the manager's own random key, so the
// digest held in memory cannot be checked against guesses.
func (m *Manager) fingerprintOf(c Credentials) fingerprint {
	mac := hmac.New(sha256.New, m.fpKey[:])
	_, _ = mac.Write([]byte(string(c.Method) + "\x00" + c.Username + "\x00" + c.Secret)) // a hash never fails to write
	var fp fingerprint
	copy(fp[:], mac.Sum(nil))
	return fp
}

// loginStateLocked returns account's login state, making it if needed.
// m.mu must be held.
func (m *Manager) loginStateLocked(account string) *loginState {
	st, ok := m.logins[account]
	if !ok {
		st = &loginState{}
		m.logins[account] = st
	}
	return st
}

// admission is what admit decided: the attempt and generation the
// credentials go out under, and whether they are the one login of a
// retry window.
type admission struct {
	proto   Protocol
	attempt uint64
	gen     uint64
	retry   bool
}

// admit decides whether a login of account over proto may go out now,
// waiting while another caller holds the account's logins (Exclusive) or
// until ctx ends. Every check is made under one lock, so a caller that
// waited while another login parked the account gets its RequiredError
// and never sends the refused secret again.
//
// While proto is retrying, one login goes out per backoff window, across
// every caller, and the rest get a RetryError without the secret. An HTTP
// login never takes a window: while IMAP is retrying it gets the
// RetryError too, for the whole retry, until an IMAP login reports how it
// went: a calendar server never reports a refusal, so it would otherwise
// resend a revoked password at every poll. An SMTP retry resolves only at
// the next send, so it does not hold calendar requests.
func (m *Manager) admit(ctx context.Context, account string, proto Protocol) (admission, error) {
	for {
		adm, wait, err := m.tryAdmit(ctx, account, proto)
		if wait == nil {
			return adm, err
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return admission{}, ctx.Err()
		}
	}
}

// tryAdmit is one pass of admit. A non-nil wait is a hold to wait out
// before trying again.
func (m *Manager) tryAdmit(ctx context.Context, account string, proto Protocol) (admission, <-chan struct{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if hint, ok := m.required[account]; ok {
		return admission{}, nil, &RequiredError{Account: account, Hint: hint}
	}
	// The probe fills only the IMAP server's session table, so the hold
	// leaves SMTP and calendar logins alone.
	if cur := m.exclusive[account]; proto == ProtocolIMAP && cur != nil && ctx.Value(exclusiveKey{}) != cur {
		return admission{}, cur.done, nil
	}
	st := m.loginStateLocked(account)
	adm := admission{proto: proto, gen: m.accountGen[account]}
	if proto == ProtocolHTTP {
		if rs := &st.retry[ProtocolIMAP]; rs.retrying() {
			// The window may be open, waiting for an IMAP login: the
			// request still waits for that login, since a calendar never
			// reports how its own went.
			return admission{}, nil, &RetryError{Account: account, At: maxTime(rs.retryAt, m.now())}
		}
		return adm, nil, nil
	}
	rs := &st.retry[proto]
	adm.attempt = rs.attempt
	if !rs.retrying() {
		return adm, nil, nil
	}
	now := m.now()
	if now.Before(rs.retryAt) {
		return admission{}, nil, &RetryError{Account: account, At: rs.retryAt}
	}
	// The window starts again now, so a retry that dies without an
	// answer, such as on a network error, is not followed by another
	// until the window has passed again.
	rs.retryAt = now.Add(retryBackoff[rs.step-1])
	m.logger.Info("retrying a refused login", "account", account, "protocol", proto.String(),
		"step", rs.step, "refusals", rs.refusals, "windows", rs.windows)
	adm.retry = true
	return adm, nil, nil
}

// unadmit hands back a retry window whose login never went out, because
// the credentials could not be read or refreshed, so the next caller may
// try at once rather than wait out the window.
func (m *Manager) unadmit(account string, adm admission) {
	if !adm.retry {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.logins[account]
	if !ok || m.accountGen[account] != adm.gen {
		return
	}
	if rs := &st.retry[adm.proto]; rs.retrying() && rs.attempt == adm.attempt {
		rs.retryAt = m.now()
	}
}

// Accepted records that a login with creds, which Credentials or
// SMTPCredentials issued for account, got in. The secret is proven from
// then on, until it changes, and the protocol's retry ends; another
// protocol's retry goes on. Call the returned func once the session ends;
// calling it again does nothing. Only IMAP sessions count as open.
// Credentials for HTTP prove nothing, and Accepted ignores them.
func (m *Manager) Accepted(account string, creds Credentials) (release func()) {
	if creds.proto == ProtocolHTTP {
		return func() {}
	}
	fp := m.fingerprintOf(creds)
	m.mu.Lock()
	defer m.mu.Unlock()
	if creds.proto == ProtocolIMAP {
		if m.live[account] == nil {
			m.live[account] = map[fingerprint]int{}
		}
		m.live[account][fp]++
	}
	if m.accountGen[account] == creds.gen {
		st := m.loginStateLocked(account)
		rs := &st.retry[creds.proto]
		if rs.retrying() {
			m.logger.Info("login works again", "account", account, "protocol", creds.proto.String(), "refusals", rs.refusals, "windows", rs.windows)
		}
		st.proven = true
		if creds.proto == ProtocolIMAP {
			st.verified = m.now()
		}
		// The attempt moves on, so a refusal of a login that went out
		// before this one got in is not counted.
		*rs = retryState{attempt: rs.attempt + 1}
	}
	if creds.proto != ProtocolIMAP {
		return func() {}
	}
	released := false
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if released {
			return
		}
		released = true
		if m.live[account][fp]--; m.live[account][fp] <= 0 {
			delete(m.live[account], fp)
		}
	}
}

// Rejected records that an IMAP server refused creds, which Credentials
// issued for account, and returns what the refusal means:
//
//   - ErrSessionLimit when IMAP sessions logged in with the same secret
//     are still open, whatever its generation: the server is over its
//     session cap. The first maxLimitStreak such refusals in a row hold
//     nothing; later ones start a retry and return a *RetryError.
//   - a *RejectedError when the account is parked: the secret never got in
//     under its current generation, parkAfter refusals in a row met no
//     open session of it, or parkAfterWindows retry windows were refused.
//     chainmail stops using it until a human changes a secret or logs in
//     again.
//   - a *RetryError when the secret had got in before: the protocol waits
//     and tries once more, as retryBackoff says.
//
// If account's secrets changed since creds were issued, the refusal is of
// credentials already replaced: Rejected records nothing, so the new ones
// get their chance, and returns a *RejectedError for the caller to report.
func (m *Manager) Rejected(account string, creds Credentials) error {
	return m.rejected(account, creds, ProtocolIMAP)
}

// RejectedProbe is Rejected for a pooled dial that only grew past a
// session table the pool met before. While IMAP sessions of the same
// secret are open, its refusal is the table, not the secret: it returns
// ErrSessionLimit and counts nowhere, neither towards the limit streak nor
// a retry. With no such session open, it is Rejected. The pool backs its
// probes off (pool.lapseLocked), so they stay few.
//
// It trusts the table only while the secret is shown to work: an IMAP
// login with it got in within probeTrust, as the pool's checks on a seat
// it freed keep showing (RejectedSeatFree). While IMAP is retrying, or
// once no login has got in for that long, a probe's refusal is Rejected,
// so a password changed under long-lived sessions is still bounded.
func (m *Manager) RejectedProbe(account string, creds Credentials) error {
	fp := m.fingerprintOf(creds)
	m.mu.Lock()
	trusted := false
	if st, ok := m.logins[account]; ok && m.accountGen[account] == creds.gen && m.live[account][fp] > 0 {
		trusted = !st.retry[ProtocolIMAP].retrying() && !st.verified.IsZero() && m.now().Sub(st.verified) < probeTrust
	}
	live := m.live[account][fp]
	m.mu.Unlock()
	if trusted {
		m.logger.Info("growth probe refused while sessions with the same credentials are open; reading it as the session table",
			"account", account, "open", live)
		return ErrSessionLimit
	}
	return m.Rejected(account, creds)
}

// probeTrust is how long after an IMAP login got in RejectedProbe reads a
// growth probe's refusal as the session table.
const probeTrust = time.Hour

// RejectedSeatFree is Rejected for an IMAP login into a seat the pool had
// just freed by logging out one of its own connections: the table had
// room for it, so its refusal is never read as a session limit, and
// counts as one that met no open session.
func (m *Manager) RejectedSeatFree(account string, creds Credentials) error {
	return m.rejectedAs(account, creds, ProtocolIMAP, true)
}

// RejectedSMTP is Rejected for a refusal of SMTP AUTH, of creds
// SMTPCredentials issued. Open IMAP sessions say nothing about an SMTP
// server's limits, so it never reads a refusal as a session limit, though
// an open IMAP session of the same secret still proves it.
func (m *Manager) RejectedSMTP(account string, creds Credentials) error {
	return m.rejected(account, creds, ProtocolSMTP)
}

// rejected is Rejected for a refusal over proto.
func (m *Manager) rejected(account string, creds Credentials, proto Protocol) error {
	return m.rejectedAs(account, creds, proto, false)
}

// rejectedAs is rejected, for a login into a seat known to be free when
// seatFree is set.
func (m *Manager) rejectedAs(account string, creds Credentials, proto Protocol, seatFree bool) error {
	acct, err := m.cfg.Account(account)
	if err != nil {
		return &RejectedError{Err: err}
	}
	what, fix := "password", "run: chainmail secret set "+PasswordSecret(account)
	if acct.Auth == provider.AuthOAuth2 {
		what, fix = "access token", "run: chainmail auth login "+account
	}
	hint := "the server rejected the " + what + "; " + fix
	refused := &RejectedError{Hint: hint, Err: errRefused}
	fp := m.fingerprintOf(creds)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accountGen[account] != creds.gen {
		return refused
	}
	st := m.loginStateLocked(account)
	rs := &st.retry[proto]
	// An open IMAP session with the same secret proves it as well as a
	// login under this generation would. Only an IMAP refusal can be the
	// IMAP server's session limit.
	open := m.live[account][fp]
	live := 0
	if proto == ProtocolIMAP && !seatFree {
		live = open
	}
	switch {
	case live > 0 && !rs.retrying() && rs.limitStreak < maxLimitStreak:
		rs.limitStreak++
		m.logger.Info("login refused while other sessions with the same credentials are open; reading it as a session limit",
			"account", account, "open", live)
		return ErrSessionLimit
	case !st.proven && open == 0:
		m.logger.Warn("server rejected the credentials; the account needs a human",
			"account", account, "protocol", proto.String(), "proven", false)
		m.markRequiredLocked(account, hint)
		return refused
	case creds.proto == proto && creds.attempt != rs.attempt:
		// A login that went out before a refusal already counted, or
		// before a login that got in since.
		at := rs.retryAt
		if !rs.retrying() {
			at = m.now()
		}
		return &RetryError{Account: account, At: at}
	}
	if rs.retrying() {
		rs.windows++
	}
	rs.attempt++
	rs.step = min(rs.step+1, len(retryBackoff))
	if live == 0 {
		rs.refusals++
	}
	switch {
	case rs.refusals >= parkAfter:
		m.logger.Warn("server rejected the credentials; the account needs a human",
			"account", account, "protocol", proto.String(), "proven", true, "refusals", rs.refusals)
		m.markRequiredLocked(account, hint)
		return refused
	case rs.windows >= parkAfterWindows:
		m.logger.Warn("server kept refusing the credentials while a session of them stayed open; the account needs a human",
			"account", account, "protocol", proto.String(), "windows", rs.windows, "open", live)
		hint = "the server kept refusing the " + what + " while an older session of it stayed logged in; if it changed, " + fix
		m.markRequiredLocked(account, hint)
		return &RejectedError{Hint: hint, Err: errRefused}
	}
	rs.retryAt = m.now().Add(retryBackoff[rs.step-1])
	// The next login refreshes an OAuth access token rather than resend
	// the one refused.
	delete(m.sources, account)
	m.logger.Warn("server refused credentials that worked before; retrying later",
		"account", account, "protocol", proto.String(), "refusals", rs.refusals, "windows", rs.windows,
		"open", live, "retry_at", rs.retryAt.UTC().Format(time.RFC3339))
	return &RetryError{Account: account, At: rs.retryAt, Limit: live > 0}
}

// errRefused is the cause of the RejectedError Rejected returns. Callers
// that hold the server's reply put it in their own RejectedError instead.
var errRefused = errors.New("the server refused the credentials")

// exclusive is a hold on an account's logins: while it is held, only
// callers with its context get credentials.
type exclusive struct{ done chan struct{} }

type exclusiveKey struct{}

// Exclusive gives ctx sole use of account's IMAP logins until end is
// called: Credentials for the account with any other context waits until
// then, or until that context ends. SMTP and calendar logins go on: the
// probe fills only the IMAP server's session table. The connection-limit probe
// takes it, for the few seconds it dials, so no other login of the account
// meets the server's session table the probe fills, and none is refused
// for it. A second Exclusive for the account waits for the first to end.
func (m *Manager) Exclusive(ctx context.Context, account string) (context.Context, func(), error) {
	ex := &exclusive{done: make(chan struct{})}
	for {
		m.mu.Lock()
		cur := m.exclusive[account]
		if cur == nil {
			m.exclusive[account] = ex
			m.mu.Unlock()
			break
		}
		m.mu.Unlock()
		select {
		case <-cur.done:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	m.logger.Debug("holding the account's logins", "account", account)
	ended := false
	end := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if ended {
			return
		}
		ended = true
		delete(m.exclusive, account)
		close(ex.done)
	}
	return context.WithValue(ctx, exclusiveKey{}, ex), end, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
