package daemon

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	chainmailv1 "github.com/yaklabco/chainmail/gen/chainmail/v1"
	"github.com/yaklabco/chainmail/internal/api"
	"github.com/yaklabco/chainmail/internal/audit"
	"github.com/yaklabco/chainmail/internal/auth"
	"github.com/yaklabco/chainmail/internal/config"
	"github.com/yaklabco/chainmail/internal/mailstore/imapstore"
	"github.com/yaklabco/chainmail/internal/sender"
)

type accountService struct {
	s *Server
}

func (a *accountService) ListAccounts(ctx context.Context, req *connect.Request[chainmailv1.ListAccountsRequest]) (*connect.Response[chainmailv1.ListAccountsResponse], error) {
	c, err := callerOf(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	resp, listErr := a.list()
	if err := a.s.record(ctx, c, audit.Entry{Action: "accounts.list"}, listErr); err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (a *accountService) list() (*chainmailv1.ListAccountsResponse, error) {
	cfg := a.s.opts.Config
	resp := &chainmailv1.ListAccountsResponse{}
	for _, name := range cfg.AccountNames() {
		acct, err := cfg.Account(name)
		if err != nil {
			return nil, err
		}
		st, err := a.s.auth.State(name)
		if err != nil {
			return nil, err
		}
		pb := &chainmailv1.Account{
			Name:         name,
			Provider:     acct.Provider.Name,
			Address:      acct.Address,
			AuthMethod:   string(acct.Auth),
			AuthState:    chainmailv1.AuthState_AUTH_STATE_OK,
			Capabilities: a.capabilities(),
		}
		switch {
		case st.Required:
			pb.AuthState = chainmailv1.AuthState_AUTH_STATE_REQUIRED
			pb.AuthDetail = st.Detail
		case st.Retrying:
			pb.AuthState = chainmailv1.AuthState_AUTH_STATE_RETRYING
			pb.AuthDetail = st.Detail
			if !st.RetryAt.IsZero() {
				pb.AuthRetryAt = timestamppb.New(st.RetryAt)
			}
		}
		resp.Accounts = append(resp.Accounts, pb)
	}
	return resp, nil
}

// capabilities is what the policy lets agents do on an account, as the
// organize gate decides it. The per-account policy table holds only
// send_allow, so today both flags are the global settings for every account.
func (a *accountService) capabilities() *chainmailv1.AccountCapabilities {
	return &chainmailv1.AccountCapabilities{
		AllowExpunge:      a.s.policy.AllowExpunge(),
		AllowFolderDelete: a.s.policy.AllowFolderDelete(),
	}
}

func (a *accountService) TestAccount(ctx context.Context, req *connect.Request[chainmailv1.TestAccountRequest]) (*connect.Response[chainmailv1.TestAccountResponse], error) {
	c, err := callerOf(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	target, testErr := accountTarget(req.Msg.GetAccount())
	var resp *chainmailv1.TestAccountResponse
	if testErr == nil {
		resp, testErr = a.test(ctx, target)
	}
	entry := audit.Entry{Account: target, Action: "account.test"}
	if testErr == nil {
		for _, check := range []*chainmailv1.Check{resp.GetImap(), resp.GetSmtp()} {
			if check.GetOk() {
				continue
			}
			entry.Result = audit.ResultError
			// A rejection parked the account, so it is the reason worth keeping.
			if entry.Reason == "" || check.GetReason() == api.ReasonAuthRejected {
				entry.Reason = check.GetReason()
			}
		}
	}
	// A failure before the checks, such as a token refresh, can carry the
	// token server's own text, so it gets fixed text like any MessageService
	// failure. The checks' own diagnostics stay in resp, which agents read
	// as untrusted.
	if err := a.s.record(ctx, c, entry, messageErr(testErr)); err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// ProbeLimits measures how many IMAP connections each account allows, then
// resizes its pool. Accounts are probed concurrently, and a failed probe
// fails only its account.
func (a *accountService) ProbeLimits(ctx context.Context, req *connect.Request[chainmailv1.ProbeLimitsRequest]) (*connect.Response[chainmailv1.ProbeLimitsResponse], error) {
	c, err := callerOf(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	accts, err := a.s.probeTargets(req.Msg.GetAccounts())
	if err != nil {
		return nil, a.s.record(ctx, c, audit.Entry{Action: actionProbe}, err)
	}
	resp, err := a.s.probeLimits(ctx, c, accts)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (a *accountService) test(ctx context.Context, name string) (*chainmailv1.TestAccountResponse, error) {
	acct, err := a.s.opts.Config.Account(name)
	if err != nil {
		return nil, err
	}
	// One test per account at a time: a caller that waited sees the
	// account parked by a rejection instead of logging in with the same
	// bad password again.
	unlock, err := a.s.accountLocks.lock(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	creds, err := a.s.auth.Credentials(ctx, name)
	if err != nil {
		return nil, err
	}
	resp := &chainmailv1.TestAccountResponse{Account: name}
	var refusedIMAP bool
	resp.Imap, refusedIMAP = a.check(ctx, name, creds, a.s.auth.Rejected, func(ctx context.Context) ([]string, error) {
		sess, err := imapstore.Dial(ctx, acct.IMAP, creds, imapstore.DialOptions{RootCAs: a.s.opts.RootCAs})
		if err != nil {
			return nil, err
		}
		caps := sess.Capabilities()
		if err := sess.Close(); err != nil {
			a.s.opts.Logger.Warn("closing IMAP test session", "account", name, "reason", apiReason(err))
		}
		return caps, nil
	})
	if resp.Imap.GetReason() == api.ReasonAuthRejected {
		// Providers such as Hostinger count IMAP and SMTP failures together
		// toward a lockout, so a rejected login is not tried again.
		resp.Smtp = &chainmailv1.Check{Reason: api.ReasonAuthRejected, Error: "not attempted: the IMAP server rejected the same credentials"}
		return resp, nil
	}
	if refusedIMAP {
		// The IMAP server refused credentials that logged in before, or
		// refused them while it held other sessions of them. Either way
		// they are not sent again for the test.
		resp.Smtp = &chainmailv1.Check{Reason: api.ReasonServerUnavailable, Error: "not attempted: the IMAP server refused the same credentials, which logged in before"}
		return resp, nil
	}
	// SMTP keeps a retry state of its own, so it gets credentials of its own.
	smtpCreds, err := a.s.auth.SMTPCredentials(ctx, name)
	if err != nil {
		cerr := toConnectError(err)
		d := api.Detail(cerr)
		resp.Smtp = &chainmailv1.Check{Reason: d.GetReason(), Error: "not attempted: " + cerr.Message()}
		return resp, nil
	}
	resp.Smtp, _ = a.check(ctx, name, smtpCreds, a.s.auth.RejectedSMTP, func(ctx context.Context) ([]string, error) {
		return nil, sender.Probe(ctx, acct.SMTP, smtpCreds, sender.DialOptions{RootCAs: a.s.opts.RootCAs})
	})
	return resp, nil
}

// check runs one connection test with creds, and tells the auth manager
// how the login went: a success proves the credentials, and a refusal goes
// to rejected. A refusal of credentials that never logged in marks the
// account as needing a human, so chainmail stops retrying credentials that
// could lock it out, unless a human replaced them while the test ran. A
// refusal of credentials that logged in before, or one read as the
// server's session limit, is SERVER_UNAVAILABLE. Server trouble and
// timeouts say nothing about the credentials and leave the auth state
// alone. refused reports whether the server refused the credentials,
// whatever that meant.
func (a *accountService) check(ctx context.Context, account string, creds auth.Credentials,
	rejected func(string, auth.Credentials) error, run func(context.Context) ([]string, error),
) (c *chainmailv1.Check, refused bool) {
	start := a.s.opts.Now()
	caps, err := run(ctx)
	c = &chainmailv1.Check{
		Ok:           err == nil,
		Capabilities: caps,
		LatencyMs:    a.s.opts.Now().Sub(start).Milliseconds(),
	}
	if err == nil {
		// The test's session has logged out by now.
		a.s.auth.Accepted(account, creds)()
		return c, false
	}
	c.Error = err.Error()
	switch {
	case errors.Is(err, auth.ErrRejected):
		refused = true
		verdict := rejected(account, creds)
		var parked *auth.RejectedError
		if errors.As(verdict, &parked) {
			c.Reason = api.ReasonAuthRejected
			break
		}
		c.Reason = api.ReasonServerUnavailable
		c.Error = verdict.Error() + ": " + c.Error
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		// A canceled request is reported as TIMEOUT, as toConnectError does.
		c.Reason = api.ReasonTimeout
	default:
		c.Reason = api.ReasonServerUnavailable
	}
	return c, refused
}

// invalidTarget stands in for a client-supplied name that failed
// validation. Such a name can be any bytes of any size, and the audit log
// is append-only, so it never records one. Parentheses fit neither name
// pattern, so it cannot be mistaken for a real name, and encoding/json
// leaves them unescaped.
const invalidTarget = "(invalid)"

var errInvalidAccountName = errors.New("invalid account name")

// accountTarget returns account for the audit log, or invalidTarget and an
// error when it cannot be an account name. The error leaves the name out.
func accountTarget(account string) (string, error) {
	if config.ValidName(account) {
		return account, nil
	}
	return invalidTarget, errInvalidAccountName
}

// keyedLock is a set of mutexes, one per key, that waiters can give up on.
// Keys are configured account names, so the set stays small.
type keyedLock struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

// lock waits until key is free or ctx ends. The caller must call unlock
// exactly once.
func (l *keyedLock) lock(ctx context.Context, key string) (unlock func(), err error) {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]chan struct{}{}
	}
	ch, ok := l.locks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		l.locks[key] = ch
	}
	l.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
