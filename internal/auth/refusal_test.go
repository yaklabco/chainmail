package auth_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yaklabco/chainmail/internal/auth"
	"github.com/yaklabco/chainmail/internal/config"
	"github.com/yaklabco/chainmail/internal/testutil/oauthtest"
)

// proven logs account in once, closes that session, and returns fresh
// credentials for the next login.
func (f *fixture) proven(t *testing.T, account string) auth.Credentials {
	t.Helper()
	f.m.Accepted(account, f.credentials(t, account))()
	return f.credentials(t, account)
}

func requireRetrying(t *testing.T, err error, at time.Time) {
	t.Helper()
	var re *auth.RetryError
	if !errors.As(err, &re) {
		t.Fatalf("err = %v, want *auth.RetryError", err)
	}
	if !errors.Is(err, auth.ErrRetrying) || errors.Is(err, auth.ErrRejected) || errors.Is(err, auth.ErrAuthRequired) {
		t.Errorf("err = %v, want ErrRetrying and neither ErrRejected nor ErrAuthRequired", err)
	}
	if !re.At.Equal(at) {
		t.Errorf("retry at %v, want %v", re.At, at)
	}
}

func requireState(t *testing.T, f *fixture, account string, want auth.State) {
	t.Helper()
	st, err := f.m.State(account)
	if err != nil {
		t.Fatal(err)
	}
	if st.Required != want.Required || st.Retrying != want.Retrying || !st.RetryAt.Equal(want.RetryAt) {
		t.Errorf("State = %+v, want required %t, retrying %t, retry at %v", st, want.Required, want.Retrying, want.RetryAt)
	}
}

func TestRefusalOfNeverProvenPasswordParks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "typo")
	err := f.m.Rejected("host", f.credentials(t, "host"))
	var rejected *auth.RejectedError
	if !errors.As(err, &rejected) || !strings.Contains(rejected.Hint, "secret set accounts/host") {
		t.Fatalf("Rejected = %v, want a RejectedError with the secret set hint", err)
	}
	_, err = f.m.Credentials(t.Context(), "host")
	requireHint(t, err, "rejected")
	requireState(t, f, "host", auth.State{Required: true})
}

func TestRefusalOfProvenPasswordRetriesAfterBackoff(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	creds := f.proven(t, "host")
	start := f.clock.Now()

	requireRetrying(t, f.m.Rejected("host", creds), start.Add(2*time.Minute))
	requireState(t, f, "host", auth.State{Retrying: true, RetryAt: start.Add(2 * time.Minute)})
	_, err := f.m.Credentials(t.Context(), "host")
	requireRetrying(t, err, start.Add(2*time.Minute))

	f.clock.Advance(2 * time.Minute)
	retry := f.credentials(t, "host")
	// One login per window: everyone else waits for that one's outcome.
	_, err = f.m.Credentials(t.Context(), "host")
	requireRetrying(t, err, start.Add(4*time.Minute))

	f.m.Accepted("host", retry)()
	requireState(t, f, "host", auth.State{})
	for range 3 {
		f.credentials(t, "host")
	}
}

func TestProvenPasswordParksAfterRepeatedRefusals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	creds := f.proven(t, "host")
	now := f.clock.Now()
	requireRetrying(t, f.m.Rejected("host", creds), now.Add(2*time.Minute))
	for _, wait := range []time.Duration{2 * time.Minute, 10 * time.Minute} {
		f.clock.Advance(wait)
		retry := f.credentials(t, "host")
		err := f.m.Rejected("host", retry)
		var re *auth.RetryError
		if !errors.As(err, &re) {
			t.Fatalf("Rejected after %v = %v, want a RetryError", wait, err)
		}
	}
	requireState(t, f, "host", auth.State{Retrying: true, RetryAt: f.clock.Now().Add(30 * time.Minute)})
	f.clock.Advance(30 * time.Minute)
	err := f.m.Rejected("host", f.credentials(t, "host"))
	var rejected *auth.RejectedError
	if !errors.As(err, &rejected) || !strings.Contains(rejected.Hint, "secret set accounts/host") {
		t.Fatalf("fourth Rejected = %v, want a RejectedError: the account parks", err)
	}
	_, err = f.m.Credentials(t.Context(), "host")
	requireHint(t, err, "secret set accounts/host")
	requireState(t, f, "host", auth.State{Required: true})
}

func TestRetryBackoffGrows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	creds := f.proven(t, "host")
	requireRetrying(t, f.m.Rejected("host", creds), f.clock.Now().Add(2*time.Minute))
	f.clock.Advance(2 * time.Minute)
	requireRetrying(t, f.m.Rejected("host", f.credentials(t, "host")), f.clock.Now().Add(10*time.Minute))
	f.clock.Advance(10 * time.Minute)
	requireRetrying(t, f.m.Rejected("host", f.credentials(t, "host")), f.clock.Now().Add(30*time.Minute))
}

func TestConcurrentRefusalsCountOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	f.proven(t, "host")
	// Five logins go out at once, before any of them is refused.
	var inFlight []auth.Credentials
	for range 5 {
		inFlight = append(inFlight, f.credentials(t, "host"))
	}
	at := f.clock.Now().Add(2 * time.Minute)
	for _, c := range inFlight {
		requireRetrying(t, f.m.Rejected("host", c), at)
	}
	f.clock.Advance(2 * time.Minute)
	// The retry's refusal is the second, not the sixth.
	requireRetrying(t, f.m.Rejected("host", f.credentials(t, "host")), f.clock.Now().Add(10*time.Minute))
}

func TestOneRetryPerWindowUnderConcurrentCallers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	requireRetrying(t, f.m.Rejected("host", f.proven(t, "host")), f.clock.Now().Add(2*time.Minute))
	f.clock.Advance(2 * time.Minute)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		granted int
	)
	for range 32 {
		wg.Go(func() {
			_, err := f.m.Credentials(t.Context(), "host")
			switch {
			case err == nil:
				mu.Lock()
				granted++
				mu.Unlock()
			case !errors.Is(err, auth.ErrRetrying):
				t.Errorf("Credentials = %v, want nil or ErrRetrying", err)
			}
		})
	}
	wg.Wait()
	if granted != 1 {
		t.Errorf("%d callers got credentials, want 1: one login per window", granted)
	}
}

func TestLoginOfOlderCredentialsClearsRetrying(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	f.proven(t, "host")
	a, b := f.credentials(t, "host"), f.credentials(t, "host")
	requireRetrying(t, f.m.Rejected("host", a), f.clock.Now().Add(2*time.Minute))
	// b went out before a was refused, and got in: the password works.
	f.m.Accepted("host", b)()
	requireState(t, f, "host", auth.State{})
	f.credentials(t, "host")
}

func TestRefusalWhileSessionsAreLiveIsALimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	live := f.credentials(t, "host")
	release := f.m.Accepted("host", live)
	// Two more connections are refused while the first is logged in, as
	// a server over its session cap refuses them with a bare NO.
	for range 2 {
		if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) || errors.Is(err, auth.ErrRejected) {
			t.Fatalf("Rejected with a live session = %v, want ErrSessionLimit and not ErrRejected", err)
		}
		requireState(t, f, "host", auth.State{})
	}
	// A third in a row with no login between is not read as a limit any
	// more, so a password revoked under a live session cannot be resent
	// on every dial.
	requireRetrying(t, f.m.Rejected("host", f.credentials(t, "host")), f.clock.Now().Add(2*time.Minute))
	release()
}

func TestLiveSessionLoginResetsTheLimitStreak(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	defer release()
	for range 3 {
		if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) {
			t.Fatalf("Rejected = %v, want ErrSessionLimit", err)
		}
		if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) {
			t.Fatalf("Rejected = %v, want ErrSessionLimit", err)
		}
		f.m.Accepted("host", f.credentials(t, "host"))()
	}
}

func TestClosedSessionsAreNotLive(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	release()
	release() // a second release changes nothing
	requireRetrying(t, f.m.Rejected("host", f.credentials(t, "host")), f.clock.Now().Add(2*time.Minute))
}

func TestSecretChangeForgetsTheProof(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	f.set(t, auth.PasswordSecret("host"), "new-typo")
	f.m.SecretChanged(auth.PasswordSecret("host"))
	// The old password's session ending does not count against the new one.
	release()
	err := f.m.Rejected("host", f.credentials(t, "host"))
	var rejected *auth.RejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("Rejected = %v, want a RejectedError: the new password never logged in", err)
	}
}

func TestSecretChangeEndsRetrying(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	requireRetrying(t, f.m.Rejected("host", f.proven(t, "host")), f.clock.Now().Add(2*time.Minute))
	f.m.SecretChanged(auth.PasswordSecret("host"))
	requireState(t, f, "host", auth.State{})
	f.credentials(t, "host")
}

func TestAcceptedOfReplacedSecretProvesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "old")
	old := f.credentials(t, "host")
	f.set(t, auth.PasswordSecret("host"), "new")
	f.m.SecretChanged(auth.PasswordSecret("host"))
	f.m.Accepted("host", old)()
	var rejected *auth.RejectedError
	if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.As(err, &rejected) {
		t.Fatalf("Rejected = %v, want a RejectedError: only the old password logged in", err)
	}
}

func TestRefusalOfProvenTokenRetriesWithAFreshToken(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.ClientSecret("g"), oauthtest.ClientSecret)
	f.set(t, auth.RefreshTokenSecret("gm"), oauthtest.RefreshToken)
	creds := f.proven(t, "gm")
	refreshes := f.oauth.Refreshes()
	requireRetrying(t, f.m.Rejected("gm", creds), f.clock.Now().Add(2*time.Minute))
	f.clock.Advance(2 * time.Minute)
	f.credentials(t, "gm")
	if f.oauth.Refreshes() == refreshes {
		t.Error("the retry reused the refused access token; want a refresh")
	}
}

func TestRetryingStateExplainsItself(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	_ = f.m.Rejected("host", f.proven(t, "host"))
	st, err := f.m.State("host")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Detail, "worked before") || !strings.Contains(st.Detail, "12:02:00 UTC") {
		t.Errorf("Detail = %q, want it to say the login worked before and when the next attempt is", st.Detail)
	}
}

func TestRefusalLogs(t *testing.T) {
	t.Parallel()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	c := &clock{now: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)}
	store := &memStore{m: map[string][]byte{auth.PasswordSecret("host"): []byte("pw")}}
	m := auth.NewManager(cfg, store, auth.WithClock(c.Now), auth.WithLogger(slog.New(slog.NewTextHandler(&buf, nil))))
	creds, err := m.Credentials(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	m.Accepted("host", creds)()
	if creds, err = m.Credentials(t.Context(), "host"); err != nil {
		t.Fatal(err)
	}
	_ = m.Rejected("host", creds)
	c.Advance(2 * time.Minute)
	retry, err := m.Credentials(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	m.Accepted("host", retry)()
	out := buf.String()
	for _, want := range []string{
		`level=WARN msg="server refused credentials that worked before; retrying later" account=host`,
		`level=INFO msg="retrying a refused login" account=host`,
		`level=INFO msg="login works again" account=host`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	requireNoSecrets(t, "log", out, "pw=")
}

func TestParkingLogs(t *testing.T) {
	t.Parallel()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	store := &memStore{m: map[string][]byte{auth.PasswordSecret("host"): []byte("pw")}}
	m := auth.NewManager(cfg, store, auth.WithLogger(slog.New(slog.NewTextHandler(&buf, nil))))
	creds, err := m.Credentials(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Rejected("host", creds)
	if want := `level=WARN msg="server rejected the credentials; the account needs a human" account=host`; !strings.Contains(buf.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, buf.String())
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent log writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSMTPRefusalIsNeverASessionLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	defer release()
	// An IMAP session is open, but the SMTP server's refusal is its own.
	requireRetrying(t, f.m.RejectedSMTP("host", f.smtpCredentials(t, "host")), f.clock.Now().Add(2*time.Minute))
}

func TestSMTPRefusalOfNeverProvenPasswordParks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	var rejected *auth.RejectedError
	if err := f.m.RejectedSMTP("host", f.smtpCredentials(t, "host")); !errors.As(err, &rejected) {
		t.Fatalf("RejectedSMTP = %v, want a RejectedError", err)
	}
	requireState(t, f, "host", auth.State{Required: true})
}

// TestSameSecretSetAgainWhileItsSessionsAreOpenIsALimit covers a human
// storing the same password again while sessions it logged in are open, as
// after `chainmail secret set` with the password already in use. The new
// generation has not logged in yet, but the open sessions prove the secret.
func TestSameSecretSetAgainWhileItsSessionsAreOpenIsALimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	defer release()
	f.set(t, auth.PasswordSecret("host"), "pw")
	f.m.SecretChanged(auth.PasswordSecret("host"))
	if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) {
		t.Fatalf("Rejected = %v, want ErrSessionLimit", err)
	}
	requireState(t, f, "host", auth.State{})
}

func TestExclusiveHoldsOtherLogins(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	probeCtx, end, err := f.m.Exclusive(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Credentials(probeCtx, "host"); err != nil {
		t.Fatalf("Credentials for the holder: %v", err)
	}
	// Another account is not held.
	f.set(t, auth.ClientSecret("g"), oauthtest.ClientSecret)
	f.set(t, auth.RefreshTokenSecret("gm"), oauthtest.RefreshToken)
	f.credentials(t, "gm")

	got := make(chan error, 1)
	go func() {
		_, err := f.m.Credentials(t.Context(), "host")
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("Credentials returned %v while another caller held the logins", err)
	case <-time.After(50 * time.Millisecond):
	}
	end()
	end() // a second end changes nothing
	select {
	case err := <-got:
		if err != nil {
			t.Errorf("Credentials after the hold ended: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Credentials still waiting after the hold ended")
	}
}

func TestExclusiveWaitEndsWithTheContext(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	_, end, err := f.m.Exclusive(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := f.m.Credentials(ctx, "host"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Credentials = %v, want the context's deadline", err)
	}
	if _, _, err := f.m.Exclusive(ctx, "host"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("second Exclusive = %v, want the context's deadline", err)
	}
}

// TestWaiterOnAHoldDoesNotResendAParkedPassword covers a login that waited
// for the probe's hold while the probe's own login parked the account: the
// waiter must get AUTH_REQUIRED, not the refused password.
func TestWaiterOnAHoldDoesNotResendAParkedPassword(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "typo")
	probeCtx, end, err := f.m.Exclusive(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	probe, err := f.m.Credentials(probeCtx, "host")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		c, err := f.m.Credentials(t.Context(), "host")
		if err == nil && c.Secret != "" {
			err = errors.New("got the parked password")
		}
		got <- err
	}()
	time.Sleep(20 * time.Millisecond) // let the waiter block on the hold
	_ = f.m.Rejected("host", probe)
	end()
	if err := <-got; !errors.Is(err, auth.ErrAuthRequired) {
		t.Errorf("waiter's Credentials = %v, want ErrAuthRequired", err)
	}
}

// TestRefusalsWhileSessionsAreOpenDoNotCountTowardsParking covers the
// account's own sessions holding the server's session table: refusals hold
// its logins, one per window, but do not count towards the fourth refusal
// that parks. Once the sessions close, four refusals park it, with the
// plain hint rather than the window cap's.
func TestRefusalsWhileSessionsAreOpenDoNotCountTowardsParking(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	for range 2 {
		if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) {
			t.Fatalf("Rejected = %v, want ErrSessionLimit", err)
		}
	}
	// One refusal starts the retry and one window is refused: two
	// refusals, neither counted, with a session open. They may still be
	// the server's session limit, and say so, so a pool caps on them.
	err := f.m.Rejected("host", f.credentials(t, "host"))
	requireRetrying(t, err, f.clock.Now().Add(2*time.Minute))
	if !errors.Is(err, auth.ErrSessionLimit) {
		t.Errorf("retry refusal with a session open = %v, want it to match ErrSessionLimit too", err)
	}
	f.clock.Advance(2 * time.Minute)
	requireRetrying(t, f.m.Rejected("host", f.credentials(t, "host")), f.clock.Now().Add(10*time.Minute))
	release()
	// With the session closed, three more refusals do not park: only they
	// count, and the window cap is still far.
	waits := []time.Duration{10 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for _, w := range waits {
		f.clock.Advance(w)
		requireRetrying(t, f.m.Rejected("host", f.credentials(t, "host")), f.clock.Now().Add(30*time.Minute))
	}
	f.clock.Advance(30 * time.Minute)
	var rejected *auth.RejectedError
	if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.As(err, &rejected) {
		t.Fatalf("fourth refusal with no session open = %v, want the account parked", err)
	}
	if strings.Contains(rejected.Hint, "older session") {
		t.Errorf("hint = %q, want the plain refusal hint: four refusals met no open session", rejected.Hint)
	}
}

func TestCalendarRequestsNeverTakeTheRetryWindow(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	requireRetrying(t, f.m.Rejected("host", f.proven(t, "host")), f.clock.Now().Add(2*time.Minute))
	c, err := f.m.HTTPClient("host")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		resp, err := c.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, auth.ErrRetrying) {
			t.Fatalf("calendar request before IMAP's window = %v, want ErrRetrying", err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("calendar server got %d requests before IMAP's window, want 0", n)
	}
	// The window opens, but no IMAP login has used it yet: calendar
	// requests still wait, since only an IMAP login reports how it went.
	f.clock.Advance(2 * time.Minute)
	resp, err := c.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}
	var retry *auth.RetryError
	if !errors.As(err, &retry) || retry.At.Before(f.clock.Now()) {
		t.Fatalf("calendar request with IMAP's window open = %v, want a RetryError naming no past time", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("calendar server got %d requests while IMAP retried, want 0", n)
	}
	// The request did not take the window: it is still there for mail,
	// and once an IMAP login gets in, calendar requests go on.
	f.m.Accepted("host", f.credentials(t, "host"))()
	resp, err = c.Get(srv.URL)
	if err != nil {
		t.Fatalf("calendar request after IMAP got in = %v, want it sent", err)
	}
	_ = resp.Body.Close()
}

// TestCalendarSuccessProvesNothing checks that a calendar request that
// succeeded does not prove the password: an endpoint may answer without
// checking credentials, so a refusal of a password only HTTP used parks.
func TestCalendarSuccessProvesNothing(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "typo")
	c, err := f.m.HTTPClient("host")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	var rejected *auth.RejectedError
	if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.As(err, &rejected) {
		t.Fatalf("Rejected = %v, want a RejectedError: HTTP proves nothing", err)
	}
}

// flakyStore fails every read while fail is set.
type flakyStore struct {
	*memStore
	fail atomic.Bool
}

func (s *flakyStore) Get(name string) ([]byte, error) {
	if s.fail.Load() {
		return nil, errors.New("vault unreadable")
	}
	return s.memStore.Get(name)
}

func TestFailedReadHandsBackTheRetryWindow(t *testing.T) {
	t.Parallel()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{now: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)}
	store := &flakyStore{memStore: &memStore{m: map[string][]byte{auth.PasswordSecret("host"): []byte("pw")}}}
	m := auth.NewManager(cfg, store, auth.WithClock(c.Now))
	creds, err := m.Credentials(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	m.Accepted("host", creds)()
	if creds, err = m.Credentials(t.Context(), "host"); err != nil {
		t.Fatal(err)
	}
	_ = m.Rejected("host", creds)
	c.Advance(2 * time.Minute)
	store.fail.Store(true)
	if _, err := m.Credentials(t.Context(), "host"); err == nil || errors.Is(err, auth.ErrRetrying) {
		t.Fatalf("Credentials with the vault failing = %v, want the vault's error", err)
	}
	store.fail.Store(false)
	if _, err := m.Credentials(t.Context(), "host"); err != nil {
		t.Errorf("Credentials once the vault reads again = %v, want the window no login used", err)
	}
}

// TestRevokedPasswordUnderALiveSessionParks simulates a password changed
// on the server while an IDLE session that logged in with it stays open,
// with a caller asking to log in every minute for a day. Every login is
// refused. The account must park, after a bounded number of refusals.
func TestRevokedPasswordUnderALiveSessionParks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	defer release()
	start := f.clock.Now()
	refused := 0
	var parkedAt time.Time
	for range 24 * 60 {
		c, err := f.m.Credentials(t.Context(), "host")
		switch {
		case errors.Is(err, auth.ErrAuthRequired):
			if parkedAt.IsZero() {
				parkedAt = f.clock.Now()
			}
		case errors.Is(err, auth.ErrRetrying):
		case err != nil:
			t.Fatalf("Credentials = %v", err)
		default:
			refused++
			_ = f.m.Rejected("host", c)
		}
		f.clock.Advance(time.Minute)
	}
	if parkedAt.IsZero() {
		t.Fatalf("never parked after %d refused logins in 24h", refused)
	}
	if refused > 9 {
		t.Errorf("refused logins = %d, want at most 9: 2 read as a limit, 1 to start the retry, 6 windows", refused)
	}
	if d := parkedAt.Sub(start); d > 3*time.Hour {
		t.Errorf("parked %v after the first refusal, want under 3h", d)
	}
	st, err := f.m.State("host")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Required || !strings.Contains(st.Detail, "older session") || !strings.Contains(st.Detail, "secret set accounts/host") {
		t.Errorf("State = %+v, want required with the window-cap hint", st)
	}
}

// smtpCredentials returns account's SMTP credentials, failing the test on error.
func (f *fixture) smtpCredentials(t *testing.T, account string) auth.Credentials {
	t.Helper()
	c, err := f.m.SMTPCredentials(t.Context(), account)
	if err != nil {
		t.Fatalf("SMTPCredentials(%s): %v", account, err)
	}
	return c
}

// TestSMTPSuccessDoesNotEndAnIMAPRetry covers a password SMTP takes and
// IMAP refuses: SMTP keeps working, but the IMAP retry goes on and parks
// the account after its own refusals.
func TestSMTPSuccessDoesNotEndAnIMAPRetry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	requireRetrying(t, f.m.Rejected("host", f.proven(t, "host")), f.clock.Now().Add(2*time.Minute))
	imapLogins := 1
	for range 24 * 60 {
		// A send each minute gets in.
		f.m.Accepted("host", f.smtpCredentials(t, "host"))()
		if c, err := f.m.Credentials(t.Context(), "host"); err == nil {
			imapLogins++
			var rejected *auth.RejectedError
			if errors.As(f.m.Rejected("host", c), &rejected) {
				break
			}
		}
		f.clock.Advance(time.Minute)
	}
	requireState(t, f, "host", auth.State{Required: true})
	if imapLogins != 4 {
		t.Errorf("refused IMAP logins = %d, want 4", imapLogins)
	}
}

// TestIMAPSuccessDoesNotEndAnSMTPRetry is the reverse: IMAP takes the
// password and SMTP refuses it. SMTP AUTH failures stay bounded.
func TestIMAPSuccessDoesNotEndAnSMTPRetry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	f.proven(t, "host")
	smtpLogins := 0
	for range 24 * 60 {
		f.m.Accepted("host", f.credentials(t, "host"))()
		if c, err := f.m.SMTPCredentials(t.Context(), "host"); err == nil {
			smtpLogins++
			var rejected *auth.RejectedError
			if errors.As(f.m.RejectedSMTP("host", c), &rejected) {
				break
			}
		}
		f.clock.Advance(time.Minute)
	}
	requireState(t, f, "host", auth.State{Required: true})
	if smtpLogins != 4 {
		t.Errorf("refused SMTP logins = %d, want 4", smtpLogins)
	}
}

// TestAnIMAPRetryDoesNotHoldSMTP checks that each protocol's retry gates
// only its own logins.
func TestAnIMAPRetryDoesNotHoldSMTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	requireRetrying(t, f.m.Rejected("host", f.proven(t, "host")), f.clock.Now().Add(2*time.Minute))
	f.smtpCredentials(t, "host")
	if _, err := f.m.Credentials(t.Context(), "host"); !errors.Is(err, auth.ErrRetrying) {
		t.Errorf("IMAP Credentials = %v, want ErrRetrying", err)
	}
}

// TestAnSMTPRetryDoesNotHoldCalendarOrShowAPastTime covers an SMTP refusal
// with no send after it: calendar requests go on, and the state never
// shows a retry time in the past.
func TestAnSMTPRetryDoesNotHoldCalendarOrShowAPastTime(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	f.proven(t, "host")
	requireRetrying(t, f.m.RejectedSMTP("host", f.smtpCredentials(t, "host")), f.clock.Now().Add(2*time.Minute))
	c, err := f.m.HTTPClient("host")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("calendar request while SMTP retries = %v, want it sent", err)
	}
	_ = resp.Body.Close()
	if hits.Load() != 1 {
		t.Errorf("calendar server got %d requests, want 1", hits.Load())
	}
	f.clock.Advance(3 * time.Hour)
	st, err := f.m.State("host")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Retrying || !st.RetryAt.IsZero() || !strings.Contains(st.Detail, "SMTP tries again at its next login") {
		t.Errorf("State = %+v, want retrying with no time and a detail naming the next send", st)
	}
}

// TestARefusalOfALoginOlderThanASuccessIsNotCounted covers two logins that
// went out together: one gets in, and then the other's refusal arrives.
// It went out before the success, so it starts no retry.
func TestARefusalOfALoginOlderThanASuccessIsNotCounted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	f.proven(t, "host")
	a, b := f.credentials(t, "host"), f.credentials(t, "host")
	f.m.Accepted("host", a)()
	_ = f.m.Rejected("host", b)
	requireState(t, f, "host", auth.State{})
	f.credentials(t, "host")
}

// TestSMTPRefusalWithAnOpenIMAPSessionOfTheSecretRetries covers storing the
// same password again while IMAP sessions of it are open: the new
// generation has not logged in, but an SMTP refusal does not park it.
func TestSMTPRefusalWithAnOpenIMAPSessionOfTheSecretRetries(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	defer release()
	f.m.SecretChanged(auth.PasswordSecret("host"))
	requireRetrying(t, f.m.RejectedSMTP("host", f.smtpCredentials(t, "host")), f.clock.Now().Add(2*time.Minute))
}

// TestStateRetryAtIsZeroWhenAProtocolMayAlreadyRetry covers IMAP's window
// open and SMTP's still ahead: a login may go out now, so RetryAt is unset.
func TestStateRetryAtIsZeroWhenAProtocolMayAlreadyRetry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	requireRetrying(t, f.m.Rejected("host", f.proven(t, "host")), f.clock.Now().Add(2*time.Minute))
	f.clock.Advance(time.Minute)
	requireRetrying(t, f.m.RejectedSMTP("host", f.smtpCredentials(t, "host")), f.clock.Now().Add(2*time.Minute))
	f.clock.Advance(90 * time.Second) // IMAP's window is open, SMTP's is not
	st, err := f.m.State("host")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Retrying || !st.RetryAt.IsZero() || !strings.Contains(st.Detail, "IMAP tries again at its next login") || !strings.Contains(st.Detail, "SMTP next attempt at") {
		t.Errorf("State = %+v, want retrying, no time, and a detail for each protocol", st)
	}
}

// TestGrowthProbeRefusalsCountNowhere checks that a growth probe refused
// while sessions of the secret are open is the session table: it does not
// move the limit streak or start a retry, however often it happens.
func TestGrowthProbeRefusalsCountNowhere(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	for range 50 {
		if err := f.m.RejectedProbe("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) || errors.Is(err, auth.ErrRetrying) {
			t.Fatalf("RejectedProbe = %v, want ErrSessionLimit alone", err)
		}
	}
	requireState(t, f, "host", auth.State{})
	// The streak is untouched: an ordinary refusal is still the first.
	if err := f.m.Rejected("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) || errors.Is(err, auth.ErrRetrying) {
		t.Errorf("Rejected after the probes = %v, want the streak's first ErrSessionLimit", err)
	}
	release()
	// With no session open, a probe's refusal is an ordinary one.
	requireRetrying(t, f.m.RejectedProbe("host", f.credentials(t, "host")), f.clock.Now().Add(2*time.Minute))
}

// TestTheProbeHoldLeavesSMTPAndCalendarAlone checks that Exclusive holds
// only IMAP logins: the probe fills only the IMAP server's table.
func TestTheProbeHoldLeavesSMTPAndCalendarAlone(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	_, end, err := f.m.Exclusive(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := f.m.SMTPCredentials(ctx, "host"); err != nil {
		t.Errorf("SMTPCredentials during the hold = %v, want credentials at once", err)
	}
	c, err := f.m.HTTPClient("host")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("calendar request during the hold = %v, want it sent", err)
	}
	_ = resp.Body.Close()
	if _, err := f.m.Credentials(ctx, "host"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("IMAP Credentials during the hold = %v, want it held until the deadline", err)
	}
}

// TestGrowthProbeRefusalsCountOnceTrustLapses checks that a growth probe
// is read as the table only while an IMAP login got in within the hour:
// after that, with no login to show the password works, its refusal is an
// ordinary one.
func TestGrowthProbeRefusalsCountOnceTrustLapses(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	defer release()
	if err := f.m.RejectedProbe("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) {
		t.Fatalf("RejectedProbe within the hour = %v, want ErrSessionLimit", err)
	}
	f.clock.Advance(time.Hour)
	// Untrusted, it goes to Rejected: with a session open, the streak.
	for range 2 {
		if err := f.m.RejectedProbe("host", f.credentials(t, "host")); !errors.Is(err, auth.ErrSessionLimit) {
			t.Fatalf("RejectedProbe after the hour = %v, want the streak's ErrSessionLimit", err)
		}
	}
	requireRetrying(t, f.m.RejectedProbe("host", f.credentials(t, "host")), f.clock.Now().Add(2*time.Minute))
}

// TestGrowthProbeRefusalWhileRetryingCountsAWindow checks that a growth
// probe that is also a retry window's login counts as one, so the retry
// moves on and parks rather than hold the account for ever.
func TestGrowthProbeRefusalWhileRetryingCountsAWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, auth.PasswordSecret("host"), "pw")
	release := f.m.Accepted("host", f.credentials(t, "host"))
	defer release()
	for range 2 {
		_ = f.m.Rejected("host", f.credentials(t, "host"))
	}
	requireRetrying(t, f.m.Rejected("host", f.credentials(t, "host")), f.clock.Now().Add(2*time.Minute))
	waits := []time.Duration{2 * time.Minute, 10 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, w := range waits {
		f.clock.Advance(w)
		err := f.m.RejectedProbe("host", f.credentials(t, "host"))
		var rejected *auth.RejectedError
		if errors.As(err, &rejected) {
			if i != len(waits)-1 {
				t.Fatalf("parked at window %d, want the sixth", i+1)
			}
			return
		}
		if !errors.Is(err, auth.ErrRetrying) {
			t.Fatalf("window %d probe refusal = %v, want it counted", i+1, err)
		}
	}
	t.Fatal("six refused windows did not park the account")
}
