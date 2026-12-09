package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	chainmailv1 "github.com/yaklabco/chainmail/gen/chainmail/v1"
	"github.com/yaklabco/chainmail/internal/api"
	"github.com/yaklabco/chainmail/internal/auth"
	"github.com/yaklabco/chainmail/internal/compose"
	"github.com/yaklabco/chainmail/internal/config"
	"github.com/yaklabco/chainmail/internal/imap"
	"github.com/yaklabco/chainmail/internal/limits"
	"github.com/yaklabco/chainmail/internal/mailstore/imapstore"
	"github.com/yaklabco/chainmail/internal/provider"
	"github.com/yaklabco/chainmail/internal/sender"
	"github.com/yaklabco/chainmail/internal/testutil/imaptest"
	"github.com/yaklabco/chainmail/internal/testutil/smtptest"
	"github.com/yaklabco/chainmail/internal/testutil/tlstest"
)

// sessionCapNO is how Mailwright refuses a login past its per-account
// session cap: a NO with no response code, which reads like a wrong
// password.
var sessionCapNO = &imap.Error{Type: imap.StatusResponseTypeNo, Text: "too many concurrent sessions"}

func sessionCapConfig(port int) string {
	return fmt.Sprintf(`
[accounts.local]
provider = "custom"
address = "me@example.test"
pool = 4
imap = { host = "127.0.0.1", port = %d, security = "tls" }
smtp = { host = "127.0.0.1", port = 1, security = "tls" }
`, port)
}

// TestProbeAtTheSessionCapDoesNotParkTheAccount reproduces the account a
// limits probe parked: the password is set, the probe fills the server's
// 16-session table, which refuses the next login with a bare NO, and
// another login of the account (the watch supervisor resuming) starts
// while the table is full. That login must not reach the server until the
// probe has let go, and the account must keep working.
func TestProbeAtTheSessionCapDoesNotParkTheAccount(t *testing.T) {
	t.Parallel()
	const user, password = "me@example.test", "pw"
	var (
		conns   atomic.Int32
		logins  atomic.Int32
		full    = make(chan struct{})
		proceed = make(chan struct{})
		once    sync.Once
	)
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: user, Password: password, MaxConns: 16, Conns: &conns, Logins: &logins, LimitError: sessionCapNO,
		// The first login to meet a full table is the probe's last dial.
		// It waits here, with the table full, until the test lets it go.
		Refuse: func() error {
			if conns.Load() >= 16 {
				once.Do(func() {
					close(full)
					<-proceed
				})
			}
			return nil
		},
	})
	var proceedOnce sync.Once
	letGo := func() { proceedOnce.Do(func() { close(proceed) }) }
	t.Cleanup(letGo)
	s, _ := newTestServerOptions(t, sessionCapConfig(ep.Port), Options{RootCAs: ca.Pool})
	t.Cleanup(s.drain)
	// A fresh limit, so the store's first use starts no background probe.
	if err := s.lim.store.Put(t.Context(), limits.Limit{Account: "local", IMAPCap: 16, ProbedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s.lim.probeOpts = limits.ProbeOptions{Interval: time.Millisecond}
	ctx := peerContext(t.Context())
	if err := setSecretDirect(ctx, s, auth.PasswordSecret("local"), []byte(password)); err != nil {
		t.Fatal(err)
	}
	acct := mustAccount(t, s, "local")
	// The daemon's own store holds one session, as a watch would.
	if _, err := s.stores.get(acct).ListFolders(t.Context()); err != nil {
		t.Fatalf("ListFolders before the probe: %v", err)
	}

	type answer struct {
		resp *connect.Response[chainmailv1.ProbeLimitsResponse]
		err  error
	}
	probed := make(chan answer, 1)
	go func() {
		a := &accountService{s: s}
		resp, err := a.ProbeLimits(ctx, connect.NewRequest(&chainmailv1.ProbeLimitsRequest{Accounts: []string{"local"}}))
		probed <- answer{resp, err}
	}()
	select {
	case <-full:
	case <-time.After(10 * time.Second):
		t.Fatal("the probe never filled the session table")
	}
	before := logins.Load()
	// Another login of the account, through a store of its own, starts
	// while the table is full.
	other := imapstore.New(acct, s.auth, imapstore.Options{RootCAs: ca.Pool})
	t.Cleanup(func() { _ = other.Close() })
	loginCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	listed := make(chan error, 1)
	go func() {
		_, err := other.ListFolders(loginCtx)
		listed <- err
	}()
	// Without the hold, the other login meets the full table and fails
	// at once. With it, the login waits, and sends nothing.
	select {
	case err := <-listed:
		t.Fatalf("a login during the hold returned %v before the probe let go, want it to wait", err)
	case <-time.After(2 * time.Second):
	}
	if n := logins.Load() - before; n != 0 {
		t.Errorf("%d logins reached the server while the probe held the full table, want 0", n)
	}
	letGo()
	if err := <-listed; err != nil {
		t.Errorf("a login during the probe = %v, want it to wait for the probe and get in", err)
	}

	ans := <-probed
	if ans.err != nil {
		t.Fatalf("ProbeLimits: %v", ans.err)
	}
	limitsGot := ans.resp.Msg.GetLimits()
	if len(limitsGot) != 1 || limitsGot[0].GetError() != nil || limitsGot[0].GetImapCap() != 16 {
		t.Errorf("limits = %v, want local cap 16 and no error", limitsGot)
	}
	st, err := s.auth.State("local")
	if err != nil {
		t.Fatal(err)
	}
	if st.Required || st.Retrying {
		t.Errorf("auth state = %+v, want ok: the password is right, the server was full", st)
	}
	if _, err := s.stores.get(acct).ListFolders(t.Context()); err != nil {
		t.Errorf("ListFolders after the probe: %v", err)
	}
}

// TestLoginRefusedAtTheSessionCapIsNotARejection fills the server's
// session table with logins of the account, then has the daemon's own
// store log in: the bare NO it gets is read as a session limit, not a
// wrong password, and nothing parks. The limit is only inferred, so the
// stored limit and the pool stay as they were.
func TestLoginRefusedAtTheSessionCapIsNotARejection(t *testing.T) {
	t.Parallel()
	const user, password = "me@example.test", "pw"
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: user, Password: password, MaxConns: 3, LimitError: sessionCapNO,
	})
	s, _ := newTestServerOptions(t, sessionCapConfig(ep.Port), Options{RootCAs: ca.Pool})
	t.Cleanup(s.drain)
	if err := s.lim.store.Put(t.Context(), limits.Limit{Account: "local", IMAPCap: 9, ProbedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx := peerContext(t.Context())
	if err := setSecretDirect(ctx, s, auth.PasswordSecret("local"), []byte(password)); err != nil {
		t.Fatal(err)
	}
	acct := mustAccount(t, s, "local")
	holder := imapstore.New(acct, s.auth, imapstore.Options{RootCAs: ca.Pool})
	t.Cleanup(func() { _ = holder.Close() })
	for range 3 {
		c, err := holder.ProbeDial(t.Context())
		if err != nil {
			t.Fatalf("filling the table: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
	}
	own := s.stores.get(acct)
	_, err := own.ListFolders(t.Context())
	if err == nil || errors.Is(err, auth.ErrRejected) || !errors.Is(err, auth.ErrSessionLimit) {
		t.Fatalf("ListFolders at the cap = %v, want a session limit that is not ErrRejected", err)
	}
	if got := api.Detail(toConnectError(err)).GetReason(); got != api.ReasonServerUnavailable {
		t.Errorf("reason = %s, want %s", got, api.ReasonServerUnavailable)
	}
	if st, err := s.auth.State("local"); err != nil || st.Required || st.Retrying {
		t.Errorf("auth state = %+v, %v, want ok", st, err)
	}
	if l, ok := storedLimit(t, s, "local"); !ok || l.IMAPCap != 9 {
		t.Errorf("stored limit = %+v (ok %v), want cap 9 kept: an inferred limit is not recorded", l, ok)
	}
}

// TestAccountsListShowsRetrying checks the state accounts list reports
// while a refused password that logged in before waits for its retry.
func TestAccountsListShowsRetrying(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t)
	ctx := peerContext(t.Context())
	if err := setSecretDirect(ctx, s, auth.PasswordSecret("host"), []byte("pw")); err != nil {
		t.Fatal(err)
	}
	creds, err := s.auth.Credentials(ctx, "host")
	if err != nil {
		t.Fatal(err)
	}
	s.auth.Accepted("host", creds)()
	// A later login, after the one that got in, is refused.
	if creds, err = s.auth.Credentials(ctx, "host"); err != nil {
		t.Fatal(err)
	}
	var retry *auth.RetryError
	if err := s.auth.Rejected("host", creds); !errors.As(err, &retry) {
		t.Fatalf("Rejected = %v, want a RetryError", err)
	}
	resp, err := (&accountService{s: s}).list()
	if err != nil {
		t.Fatal(err)
	}
	var host *chainmailv1.Account
	for _, a := range resp.GetAccounts() {
		if a.GetName() == "host" {
			host = a
		}
	}
	if host == nil {
		t.Fatal("no host account in the list")
	}
	if host.GetAuthState() != chainmailv1.AuthState_AUTH_STATE_RETRYING || !host.GetAuthRetryAt().AsTime().Equal(retry.At) || host.GetAuthDetail() == "" {
		t.Errorf("host = %v, want retrying at %v with a detail", host, retry.At)
	}
	// A call meanwhile is SERVER_UNAVAILABLE with a hint saying when.
	_, err = s.auth.Credentials(ctx, "host")
	d := api.Detail(toConnectError(err))
	if d.GetReason() != api.ReasonServerUnavailable || d.GetHint() == "" {
		t.Errorf("detail = %v, want SERVER_UNAVAILABLE with a hint", d)
	}
}

// composeConfig is an account whose IMAP and SMTP servers run in the test,
// with sends to example.net allowed.
func composeConfig(imapPort, smtpPort int) string {
	return fmt.Sprintf(`
[accounts.local]
provider = "custom"
address = "me@example.test"
imap = { host = "127.0.0.1", port = %d, security = "tls" }
smtp = { host = "127.0.0.1", port = %d, security = "starttls" }

[policy]
send_allow = ["*@example.net"]
`, imapPort, smtpPort)
}

// sendJobTo is a send of a short message to to, under key.
func sendJobTo(acct config.ResolvedAccount, key, to string) sendJob {
	msgID := key + "@example.test"
	raw := "From: me@example.test\r\nTo: " + to + "\r\nSubject: hi\r\nMessage-ID: <" + msgID + ">\r\n\r\nhi\r\n"
	return sendJob{
		acct: acct, key: key, hash: sha256.Sum256([]byte(key)), action: "send",
		caller: caller{uid: 1, client: "test"},
		build: func(context.Context) (compose.Message, error) {
			return compose.Message{Raw: []byte(raw), MessageID: msgID, EnvelopeFrom: acct.Address, EnvelopeTo: []string{to}}, nil
		},
	}
}

// TestASendGetsThroughWhileIMAPRetries checks that SMTP keeps a retry state
// of its own: while IMAP waits to retry a refused password, a send still
// logs in to SMTP, and its success does not end the IMAP retry.
func TestASendGetsThroughWhileIMAPRetries(t *testing.T) {
	t.Parallel()
	const user, password = "me@example.test", "pw"
	ca := tlstest.New(t)
	imapEP := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{Username: user, Password: password, Folders: []string{"Sent"}})
	smtpSrv := smtptest.StartWith(t, ca, provider.SecurityStartTLS, smtptest.Options{}, smtptest.User{Username: user, Password: password})
	s, _ := newTestServerOptions(t, composeConfig(imapEP.Port, smtpSrv.Endpoint().Port), Options{RootCAs: ca.Pool})
	t.Cleanup(s.drain)
	ctx := peerContext(t.Context())
	if err := setSecretDirect(ctx, s, auth.PasswordSecret("local"), []byte(password)); err != nil {
		t.Fatal(err)
	}
	proven, err := s.auth.Credentials(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	s.auth.Accepted("local", proven)()
	refused, err := s.auth.Credentials(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	var retry *auth.RetryError
	if err := s.auth.Rejected("local", refused); !errors.As(err, &retry) {
		t.Fatalf("Rejected = %v, want IMAP retrying", err)
	}
	acct := mustAccount(t, s, "local")
	res, err := newComposeService(s).run(ctx, sendJobTo(acct, "while-imap-retries", "you@example.net"))
	if err != nil || res.GetSent() == nil {
		t.Fatalf("send while IMAP retries = %+v, %v, want it sent", res, err)
	}
	if n := len(smtpSrv.Messages()); n != 1 {
		t.Errorf("SMTP got %d messages, want 1", n)
	}
	st, err := s.auth.State("local")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Retrying || !st.RetryAt.Equal(retry.At) {
		t.Errorf("State = %+v, want IMAP still retrying at %v: an SMTP success does not end it", st, retry.At)
	}
}

// TestAHeldSendStillRecordsItsSMTPRefusal covers a send the policy holds
// while the SMTP server refuses the password: the hold wins and saves its
// draft, and the refusal is still counted, so a policy that holds every
// send cannot resend a refused password to SMTP forever.
func TestAHeldSendStillRecordsItsSMTPRefusal(t *testing.T) {
	t.Parallel()
	const user, password = "me@example.test", "pw"
	ca := tlstest.New(t)
	imapEP := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{Username: user, Password: password, Folders: []string{"Drafts"}})
	smtpSrv := smtptest.StartWith(t, ca, provider.SecurityStartTLS, smtptest.Options{}, smtptest.User{Username: user, Password: "not-" + password})
	s, _ := newTestServerOptions(t, composeConfig(imapEP.Port, smtpSrv.Endpoint().Port), Options{RootCAs: ca.Pool})
	t.Cleanup(s.drain)
	ctx := peerContext(t.Context())
	if err := setSecretDirect(ctx, s, auth.PasswordSecret("local"), []byte(password)); err != nil {
		t.Fatal(err)
	}
	acct := mustAccount(t, s, "local")
	c := newComposeService(s)
	dialed := make(chan struct{})
	c.dial = func(ctx context.Context, ep provider.Endpoint, creds auth.Credentials, opts sender.DialOptions) (*sender.Conn, error) {
		defer close(dialed)
		return sender.Dial(ctx, ep, creds, opts)
	}
	job := sendJobTo(acct, "held-refused", "you@blocked.invalid")
	build := job.build
	job.build = func(ctx context.Context) (compose.Message, error) {
		<-dialed // the dial has been refused before the hold decides
		return build(ctx)
	}
	res, err := c.run(ctx, job)
	if err != nil || res.GetHeld() == nil {
		t.Fatalf("run = %+v, %v, want held", res, err)
	}
	st, err := s.auth.State("local")
	if err != nil {
		t.Fatal(err)
	}
	// Saving the draft proved the password over IMAP, so the SMTP refusal
	// starts an SMTP retry rather than parking the account.
	if st.Required || !st.Retrying || !strings.Contains(st.Detail, "SMTP") {
		t.Errorf("State = %+v, want SMTP retrying: the held send's refusal is counted", st)
	}
	if _, err := s.auth.SMTPCredentials(ctx, "local"); !errors.Is(err, auth.ErrRetrying) {
		t.Errorf("SMTPCredentials after the held send = %v, want ErrRetrying", err)
	}
}
