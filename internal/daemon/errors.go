package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	"github.com/yaklabco/chainmail/internal/api"
	"github.com/yaklabco/chainmail/internal/auth"
	"github.com/yaklabco/chainmail/internal/calcache"
	"github.com/yaklabco/chainmail/internal/calendar"
	"github.com/yaklabco/chainmail/internal/calstore"
	"github.com/yaklabco/chainmail/internal/calstore/caldav"
	"github.com/yaklabco/chainmail/internal/calstore/google"
	"github.com/yaklabco/chainmail/internal/config"
	"github.com/yaklabco/chainmail/internal/items"
	"github.com/yaklabco/chainmail/internal/mailstore"
	"github.com/yaklabco/chainmail/internal/query"
	"github.com/yaklabco/chainmail/internal/ref"
	"github.com/yaklabco/chainmail/internal/rules"
	"github.com/yaklabco/chainmail/internal/vault"
)

var invalidArgument = []error{
	vault.ErrInvalidName, vault.ErrEmptyValue,
	auth.ErrNotOAuth, auth.ErrNoPendingLogin, auth.ErrLoginExpired,
	auth.ErrStateMismatch, auth.ErrConsentDenied, auth.ErrNoRefreshToken,
	errNULPassword,
}

// toConnectError maps a Go error to a Connect error with a stable reason.
func toConnectError(err error) *connect.Error {
	var (
		required    *auth.RequiredError
		rejected    *auth.RejectedError
		badName     *secretNameError
		badArg      *argError
		denied      *deniedError
		syntaxErr   *query.SyntaxError
		noFolder    *mailstore.FolderNotFoundError
		invalidItem *items.InvalidError
		invalidRule *rules.InvalidError
		calAuth     *calendarAuthError
		calRefused  *calendarRefusal
	)
	var retry *auth.RetryError
	switch {
	case errors.As(err, &retry):
		return api.New(connect.CodeUnavailable, api.ReasonServerUnavailable,
			"chainmail logs in again at "+retry.At.UTC().Format(time.RFC3339)+"; see: chainmail accounts list", err)
	case errors.Is(err, auth.ErrSessionLimit):
		return api.New(connect.CodeUnavailable, api.ReasonServerUnavailable, "the server is at its session limit for the account; chainmail tries again as sessions free up, within 30 minutes", err)
	case errors.As(err, &required):
		return api.New(connect.CodeUnauthenticated, api.ReasonAuthRequired, required.Hint, err)
	case errors.As(err, &rejected):
		return api.New(connect.CodeUnauthenticated, api.ReasonAuthRejected, rejected.Hint, err)
	case errors.Is(err, auth.ErrRejected):
		return api.New(connect.CodeUnauthenticated, api.ReasonAuthRejected, "", err)
	case errors.Is(err, config.ErrUnknownAccount):
		return api.New(connect.CodeNotFound, api.ReasonNotFound, "run: chainmail accounts list", err)
	case errors.Is(err, errInvalidAccountName):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument,
			"account names are 1 to 63 lowercase letters, digits and hyphens; run: chainmail accounts list", err)
	case errors.As(err, &badName):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, badName.hint, err)
	case errors.As(err, &badArg):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, badArg.hint, err)
	case errors.As(err, &invalidItem):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, invalidItem.Hint, err)
	case errors.As(err, &invalidRule):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, invalidRule.Hint, err)
	case errors.Is(err, items.ErrKeyMismatch):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "use a new idempotency_key for a different item", err)
	case errors.As(err, &denied):
		return api.New(connect.CodePermissionDenied, api.ReasonPolicyDenied, denied.hint, err)
	case errors.As(err, &syntaxErr):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, queryHint, err)
	case errors.Is(err, mailstore.ErrUnsupportedQuery):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "drop the operator, or search a Google account", err)
	// A write's error can carry the mail server's text, so the client sees
	// fixed text. The cause stays on the error for the daemon's logs.
	case errors.Is(err, mailstore.ErrUnsupported):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "this account does not support that action",
			&fixedTextError{msg: "the account does not support that action", err: err})
	case errors.Is(err, mailstore.ErrRefused):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "that folder cannot be changed that way",
			&fixedTextError{msg: "the mail server refused the change", err: err})
	case errors.Is(err, mailstore.ErrExists):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "a folder with that name exists",
			&fixedTextError{msg: "the folder already exists", err: err})
	case errors.Is(err, ref.ErrInvalid):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "refs come from search results; pass them unchanged", err)
	case errors.Is(err, ref.ErrInvalidCursor):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "pass next_cursor from the previous page of the same search unchanged", err)
	case isAny(err, invalidArgument):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "", err)
	case errors.Is(err, mailstore.ErrStaleRef):
		return api.New(connect.CodeNotFound, api.ReasonStaleRef, "search again", err)
	case errors.As(err, &noFolder):
		return api.New(connect.CodeNotFound, api.ReasonNotFound, folderHint,
			&fixedTextError{msg: folderMissingText(noFolder), err: err})
	case errors.As(err, &calRefused):
		return api.New(calRefused.code, calRefused.reason, calRefused.hint, err)
	case errors.As(err, &calAuth):
		return api.New(connect.CodeUnauthenticated, api.ReasonAuthRequired, "run: chainmail auth login "+calAuth.account, err)
	case errors.Is(err, calstore.ErrAuth):
		return api.New(connect.CodeUnauthenticated, api.ReasonAuthRequired, calendarAuthHint,
			&fixedTextError{msg: "the calendar server refused the account's credentials", err: err})
	case errors.Is(err, calendar.ErrInvalidRef):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, eventRefHint, err)
	case errors.Is(err, calstore.ErrConflict):
		return api.New(connect.CodeAborted, api.ReasonEventConflict, "read the event again and retry with its new etag",
			&fixedTextError{msg: "the event changed since it was read", err: err})
	case errors.Is(err, calstore.ErrReadOnly):
		return api.New(connect.CodePermissionDenied, api.ReasonCalendarReadOnly, "pick a writable calendar; chainmail calendars lists them",
			&fixedTextError{msg: "the calendar is read-only", err: err})
	case errors.Is(err, calstore.ErrNotFound), errors.Is(err, calcache.ErrNotFound):
		return api.New(connect.CodeNotFound, api.ReasonNotFound, "find events with: chainmail agenda",
			&fixedTextError{msg: "the event or calendar was not found", err: err})
	case errors.Is(err, google.ErrRequest):
		return api.New(connect.CodeInvalidArgument, api.ReasonInvalidArgument, "",
			&fixedTextError{msg: "the calendar server refused the request", err: err})
	case errors.Is(err, caldav.ErrNotAttendee):
		return api.New(connect.CodeFailedPrecondition, api.ReasonInvalidArgument, "",
			&fixedTextError{msg: "none of the account's addresses is an attendee of the event", err: err})
	case errors.Is(err, caldav.ErrSilentUnsupported):
		// The daemon never applies a held change, so it never asks for one.
		return api.New(connect.CodeFailedPrecondition, api.ReasonInvalidArgument, "make the change in the calendar app",
			&fixedTextError{msg: "the calendar server would notify attendees of this change", err: err})
	case errors.Is(err, caldav.ErrRejected):
		return api.New(connect.CodeFailedPrecondition, api.ReasonInvalidArgument, "check the event's times, attendees and recurrence rule",
			&fixedTextError{msg: "the calendar server rejected the change", err: err})
	case errors.Is(err, calstore.ErrUnavailable):
		// The error's text is calstore's fixed text and a status code.
		return api.New(connect.CodeUnavailable, api.ReasonServerUnavailable, "", err)
	case errors.Is(err, errNotReady):
		return api.New(connect.CodeFailedPrecondition, api.ReasonCacheNotReady, notReadyHint(err), err)
	case errors.Is(err, items.ErrNotFound):
		return api.New(connect.CodeNotFound, api.ReasonNotFound, itemListHint, err)
	case errors.Is(err, rules.ErrNotFound):
		return api.New(connect.CodeNotFound, api.ReasonNotFound, ruleListHint, err)
	case errors.Is(err, mailstore.ErrNotFound):
		return api.New(connect.CodeNotFound, api.ReasonNotFound, "", err)
	case errors.Is(err, context.DeadlineExceeded):
		return api.New(connect.CodeDeadlineExceeded, api.ReasonTimeout, "", err)
	case errors.Is(err, context.Canceled):
		// The client gave up. TIMEOUT keeps the exit code contract without a new reason.
		return api.New(connect.CodeCanceled, api.ReasonTimeout, "", err)
	case errors.Is(err, auth.ErrTokenEndpoint), errors.Is(err, mailstore.ErrUnavailable):
		return api.New(connect.CodeUnavailable, api.ReasonServerUnavailable, "", err)
	case errors.Is(err, mailstore.ErrMalformed):
		return api.New(connect.CodeInternal, api.ReasonMalformedResponse, "retrying will not help", err)
	default:
		return api.New(connect.CodeInternal, api.ReasonInternal, "", err)
	}
}

func isAny(err error, targets []error) bool {
	for _, target := range targets {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// argError is a bad request argument, with a hint saying what to send instead.
type argError struct {
	msg  string
	hint string
}

func (e *argError) Error() string { return e.msg }

// deniedError is a call the policy refuses, with a hint naming the setting
// that allows it.
type deniedError struct {
	msg  string
	hint string
}

func (e *deniedError) Error() string { return e.msg }

// queryHint points at the query language reference.
const queryHint = "the query language is described in: chainmail search --help"

// folderHint answers a folder the account does not have.
const folderHint = "list the account's folders: chainmail folders (MCP: list_folders)"

// folderMissingText is the client's message for a missing folder. It names
// the folder as the client gave it in the request (Requested), never as the
// store looked for it (Name): that name can carry the server's namespace
// prefix, which the server chose and a hostile one can phrase as an
// instruction. A folder the client did not name, such as the Trash a trash
// finds by its role, gets fixed text. Name stays on the error for the
// daemon's logs.
func folderMissingText(nf *mailstore.FolderNotFoundError) string {
	if nf.Requested == "" {
		return "a folder this action needs does not exist on the account"
	}
	return fmt.Sprintf("no folder %q", nf.Requested)
}
