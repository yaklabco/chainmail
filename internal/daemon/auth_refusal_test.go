package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	chainmailv1 "github.com/yaklabco/chainmail/gen/chainmail/v1"
	"github.com/yaklabco/chainmail/internal/api"
	"github.com/yaklabco/chainmail/internal/auth"
	"github.com/yaklabco/chainmail/internal/imap"
	"github.com/yaklabco/chainmail/internal/limits"
	"github.com/yaklabco/chainmail/internal/mailstore/imapstore"
	"github.com/yaklabco/chainmail/internal/provider"
	"github.com/yaklabco/chainmail/internal/testutil/imaptest"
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
// while the probe holds its sessions. The account must keep working.
func TestProbeAtTheSessionCapDoesNotParkTheAccount(t *testing.T) {
	t.Parallel()
	const user, password = "me@example.test", "pw"
	ca := tlstest.New(t)
	conns := new(atomic.Int32)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: user, Password: password, MaxConns: 16, Conns: conns, LimitError: sessionCapNO,
	})
	s, _ := newTestServerOptions(t, sessionCapConfig(ep.Port), Options{RootCAs: ca.Pool})
	t.Cleanup(s.drain)
	// Slow enough that the probe holds its sessions while the other login starts.
	s.lim.probeOpts = limits.ProbeOptions{Interval: 20 * time.Millisecond}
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
	deadline := time.Now().Add(10 * time.Second)
	for conns.Load() < 10 {
		if time.Now().After(deadline) {
			t.Fatal("the probe never filled the session table")
		}
		time.Sleep(time.Millisecond)
	}
	// Another login of the account, through a store of its own, starts
	// while the probe holds most of the table.
	other := imapstore.New(acct, s.auth, imapstore.Options{RootCAs: ca.Pool})
	t.Cleanup(func() { _ = other.Close() })
	loginCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := other.ListFolders(loginCtx); err != nil {
		t.Errorf("a login during the probe = %v, want it to wait for the probe and get in", err)
	}

	ans := <-probed
	if ans.err != nil {
		t.Fatalf("ProbeLimits: %v", ans.err)
	}
	// The store's first use may start a background probe too, which the
	// other login can overlap instead; its session, which the daemon does
	// not count, then takes one slot from the explicit probe.
	limitsGot := ans.resp.Msg.GetLimits()
	if len(limitsGot) != 1 || limitsGot[0].GetError() != nil || limitsGot[0].GetImapCap() < 15 {
		t.Errorf("limits = %v, want local cap 15 or 16 and no error", limitsGot)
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
// session table with logins of the account, then has another store of the
// account log in: the bare NO it gets is a connection limit, not a wrong
// password, and nothing parks.
func TestLoginRefusedAtTheSessionCapIsNotARejection(t *testing.T) {
	t.Parallel()
	const user, password = "me@example.test", "pw"
	ca := tlstest.New(t)
	ep := imaptest.Start(t, ca, provider.SecurityTLS, imaptest.User{
		Username: user, Password: password, MaxConns: 3, LimitError: sessionCapNO,
	})
	s, _ := newTestServerOptions(t, sessionCapConfig(ep.Port), Options{RootCAs: ca.Pool})
	t.Cleanup(s.drain)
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
	other := imapstore.New(acct, s.auth, imapstore.Options{RootCAs: ca.Pool})
	t.Cleanup(func() { _ = other.Close() })
	_, err := other.ListFolders(t.Context())
	if err == nil || errors.Is(err, auth.ErrRejected) {
		t.Fatalf("ListFolders at the cap = %v, want a refusal that is not ErrRejected", err)
	}
	if got := api.Detail(toConnectError(err)).GetReason(); got != api.ReasonServerUnavailable {
		t.Errorf("reason = %s, want %s", got, api.ReasonServerUnavailable)
	}
	if st, err := s.auth.State("local"); err != nil || st.Required || st.Retrying {
		t.Errorf("auth state = %+v, %v, want ok", st, err)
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
