package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/yaklabco/chainmail/internal/provider"
)

var (
	// ErrRetrying means a server refused a secret that had logged in
	// before, and chainmail is waiting to try it once more rather than
	// parking the account. It is temporary: callers report the account
	// unavailable. Errors that match it are *RetryError values.
	ErrRetrying = errors.New("the server refused a login that worked before; retrying later")
	// ErrSessionLimit means a server refused a login while sessions that
	// logged in with the same secret were still open. That reads as a
	// limit on concurrent sessions, not a bad secret, so callers treat it
	// as a connection limit.
	ErrSessionLimit = errors.New("login refused while other sessions with the same credentials are open")
)

// retryBackoff is how long a retrying account waits before each login it
// lets through. Each refusal moves one step on, and the last step repeats.
var retryBackoff = [...]time.Duration{2 * time.Minute, 10 * time.Minute, 30 * time.Minute}

// parkAfter is how many refusals in a row of a proven secret, each with no
// session of that secret open, park the account. With retryBackoff that is
// about 42 minutes after the first refusal.
const parkAfter = len(retryBackoff) + 1

// maxLimitStreak is how many refusals in a row, with no login between
// them, are read as a session limit while sessions with the same secret
// are open, without holding the account's other logins. Later ones hold
// them as a retry does, but never park the account while such a session
// is open: a server that lets the secret in cannot be refusing it. The
// hold keeps a password revoked under a long-lived IDLE session from being
// resent on every dial.
const maxLimitStreak = 2

// RetryError says when an account whose proven secret was refused tries
// to log in again. It matches ErrRetrying only, never ErrRejected, so
// nothing parks on it.
type RetryError struct {
	Account string
	// At is the earliest the next login may go out.
	At time.Time
}

func (e *RetryError) Error() string {
	return fmt.Sprintf("account %s: %v; next attempt at %s", e.Account, ErrRetrying, e.At.UTC().Format(time.RFC3339))
}

// Unwrap lets errors.Is(err, ErrRetrying) match.
func (e *RetryError) Unwrap() error { return ErrRetrying }

// loginState is what the manager knows of logins with an account's
// current secret. It is dropped whenever the account's generation moves,
// so a new secret starts unproven.
type loginState struct {
	// proven is set once a login with the secret got in.
	proven bool
	// limitStreak counts refusals read as a session limit since the last
	// login that got in.
	limitStreak int
	// step is the retryBackoff step the account is at, 1-based. Zero
	// means it is not retrying.
	step int
	// refusals counts refusals since the last login that got in that met
	// no open session of the secret. parkAfter of them park the account.
	refusals int
	// attempt stamps credentials, and moves on each refusal that holds the
	// account's logins, so a refusal of a login that went out before that
	// one, such as a concurrent dial, does not move the account on again.
	attempt uint64
	// retryAt is, while retrying, the earliest the next login may go out.
	retryAt time.Time
}

func (st *loginState) retrying() bool { return st.step > 0 }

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
	attempt uint64
	gen     uint64
	retry   bool
}

// admit decides whether a login of account may go out now. A parked
// account gets its RequiredError, checked under the same lock, so a caller
// that waited (Exclusive) while another login parked the account never
// sends the refused secret again. While the account is retrying, one login
// goes out per backoff window, across every caller, and the rest get a
// RetryError without the secret. A passive caller never takes the window:
// it gets the RetryError too.
func (m *Manager) admit(account string, passive bool) (admission, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if hint, ok := m.required[account]; ok {
		return admission{}, &RequiredError{Account: account, Hint: hint}
	}
	st := m.loginStateLocked(account)
	adm := admission{attempt: st.attempt, gen: m.accountGen[account]}
	if !st.retrying() {
		return adm, nil
	}
	now := m.now()
	if passive || now.Before(st.retryAt) {
		return admission{}, &RetryError{Account: account, At: st.retryAt}
	}
	// The window starts again now, so a retry that dies without an
	// answer, such as on a network error, is not followed by another
	// until the window has passed again.
	st.retryAt = now.Add(retryBackoff[st.step-1])
	m.logger.Info("retrying a refused login", "account", account, "step", st.step, "refusals", st.refusals)
	adm.retry = true
	return adm, nil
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
	if ok && m.accountGen[account] == adm.gen && st.retrying() && st.attempt == adm.attempt {
		st.retryAt = m.now()
	}
}

// Accepted records that a login with creds, which Credentials issued for
// account, got in. The secret is proven from then on, until it changes,
// and an account that was retrying is well again. Call the returned func
// once the session ends; calling it again does nothing.
func (m *Manager) Accepted(account string, creds Credentials) (release func()) {
	fp := m.fingerprintOf(creds)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live[account] == nil {
		m.live[account] = map[fingerprint]int{}
	}
	m.live[account][fp]++
	if m.accountGen[account] == creds.gen {
		st := m.loginStateLocked(account)
		if st.retrying() {
			m.logger.Info("login works again", "account", account, "refusals", st.refusals)
		}
		*st = loginState{proven: true, attempt: st.attempt}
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

// Rejected records that a server refused creds, which Credentials issued
// for account, and returns what the refusal means:
//
//   - ErrSessionLimit when sessions logged in with the same secret are
//     still open, whatever its generation: the server is over its session
//     cap. The first maxLimitStreak such refusals in a row hold nothing;
//     later ones hold the account's logins as a retry does, and return a
//     *RetryError. While such a session is open the account never parks.
//   - a *RejectedError when the account is parked: the secret never got in
//     under its current generation, or parkAfter refusals in a row met no
//     open session of it. chainmail stops using it until a human changes
//     a secret or logs in again.
//   - a *RetryError when the secret had got in before: the account waits
//     and tries once more, as retryBackoff says.
//
// If account's secrets changed since creds were issued, the refusal is of
// credentials already replaced: Rejected records nothing, so the new ones
// get their chance, and returns a *RejectedError for the caller to report.
//
// Rejected is for IMAP logins, whose open sessions the manager counts
// (Accepted). SMTP refusals go to RejectedSMTP.
func (m *Manager) Rejected(account string, creds Credentials) error {
	return m.rejected(account, creds, true)
}

// RejectedSMTP is Rejected for a refusal of SMTP AUTH. Open IMAP sessions
// say nothing about an SMTP server's limits, so it never reads a refusal
// as a session limit: it parks or retries as Rejected does otherwise.
func (m *Manager) RejectedSMTP(account string, creds Credentials) error {
	return m.rejected(account, creds, false)
}

// rejected is Rejected, reading a refusal while sessions are open as a
// session limit only when sessionLimit is set.
func (m *Manager) rejected(account string, creds Credentials, sessionLimit bool) error {
	acct, err := m.cfg.Account(account)
	if err != nil {
		return &RejectedError{Err: err}
	}
	hint := "the server rejected the password; run: chainmail secret set " + PasswordSecret(account)
	if acct.Auth == provider.AuthOAuth2 {
		hint = "the server rejected the access token; run: chainmail auth login " + account
	}
	refused := &RejectedError{Hint: hint, Err: errRefused}
	fp := m.fingerprintOf(creds)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accountGen[account] != creds.gen {
		return refused
	}
	st := m.loginStateLocked(account)
	// An open session with the same secret proves it as well as a login
	// under this generation would.
	live := 0
	if sessionLimit {
		live = m.live[account][fp]
	}
	switch {
	case live > 0 && !st.retrying() && st.limitStreak < maxLimitStreak:
		st.limitStreak++
		m.logger.Info("login refused while other sessions with the same credentials are open; reading it as a session limit",
			"account", account, "open", live)
		return ErrSessionLimit
	case !st.proven && live == 0:
		m.logger.Warn("server rejected the credentials; the account needs a human", "account", account, "proven", false)
		m.markRequiredLocked(account, hint)
		return refused
	case st.retrying() && creds.attempt != st.attempt:
		// A login that went out before a refusal already counted.
		return &RetryError{Account: account, At: st.retryAt}
	}
	st.attempt++
	st.step = min(st.step+1, len(retryBackoff))
	if live == 0 {
		st.refusals++
	}
	if st.refusals >= parkAfter {
		m.logger.Warn("server rejected the credentials; the account needs a human",
			"account", account, "proven", true, "refusals", st.refusals)
		m.markRequiredLocked(account, hint)
		return refused
	}
	st.retryAt = m.now().Add(retryBackoff[st.step-1])
	// The next login refreshes an OAuth access token rather than resend
	// the one refused.
	delete(m.sources, account)
	m.logger.Warn("server refused credentials that worked before; retrying later",
		"account", account, "refusals", st.refusals, "open", live, "retry_at", st.retryAt.UTC().Format(time.RFC3339))
	return &RetryError{Account: account, At: st.retryAt}
}

// errRefused is the cause of the RejectedError Rejected returns. Callers
// that hold the server's reply put it in their own RejectedError instead.
var errRefused = errors.New("the server refused the credentials")

// retryDetail says why account is retrying and when it next tries.
func retryDetail(at time.Time) string {
	return "the server refused a login that worked before; next attempt at " + at.UTC().Format("2006-01-02 15:04:05 MST")
}

// exclusive is a hold on an account's logins: while it is held, only
// callers with its context get credentials.
type exclusive struct{ done chan struct{} }

type exclusiveKey struct{}

// Exclusive gives ctx sole use of account's logins until end is called:
// Credentials for the account with any other context, the calendar's
// HTTP requests included, waits until then, or until that context ends.
// The connection-limit probe takes it, for the few seconds it dials, so no
// other login of the account meets the server's session table the probe
// fills, and none is refused for it. A second Exclusive for the account
// waits for the first to end.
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

// awaitExclusive waits while another caller holds account's logins
// (Exclusive), or until ctx ends.
func (m *Manager) awaitExclusive(ctx context.Context, account string) error {
	for {
		m.mu.Lock()
		cur := m.exclusive[account]
		m.mu.Unlock()
		if cur == nil || ctx.Value(exclusiveKey{}) == cur {
			return nil
		}
		select {
		case <-cur.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
