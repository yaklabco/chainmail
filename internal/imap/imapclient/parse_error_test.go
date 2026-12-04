package imapclient_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/yaklabco/chainmail/internal/imap"
	"github.com/yaklabco/chainmail/internal/imap/imapclient"
)

// A response the client cannot parse fails the command with a ParseError, so
// a caller can tell bad content from a broken connection.
func TestFetchMalformedResponseIsParseError(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want: "UID FETCH 7 (UID BODYSTRUCTURE)",
		// A body type without its subtype.
		reply: `* 1 FETCH (UID 7 BODYSTRUCTURE ("TEXT" NIL))` + "\r\n" +
			"TAG OK FETCH completed\r\n",
	})
	options := &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}
	_, err := client.Fetch(imap.UIDSetNum(7), options).Collect()
	var pe *imapclient.ParseError
	if !errors.As(err, &pe) {
		t.Fatalf("Fetch().Collect() = %v, want a *ParseError", err)
	}
	if pe.Err == nil || pe.Error() == "" {
		t.Errorf("ParseError = %#v, want the parse failure inside", pe)
	}
}

// A connection that ends in the middle of a response is not a ParseError.
func TestFetchDroppedConnectionIsNotParseError(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want:  "UID FETCH 7 (UID BODYSTRUCTURE)",
		reply: `* 1 FETCH (UID 7 BODYSTRUCTURE ("TEXT" "PLAIN" `,
	})
	options := &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}
	_, err := client.Fetch(imap.UIDSetNum(7), options).Collect()
	if err == nil {
		t.Fatal("Fetch().Collect() = nil, want an error")
	}
	var pe *imapclient.ParseError
	if errors.As(err, &pe) {
		t.Errorf("Fetch().Collect() = %v, a ParseError, want a connection error", err)
	}
}

// A LIST extension the client does not know, with a value it cannot read,
// fails the command with the decoder's error in the message.
func TestListMalformedExtensionNamesTheCause(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want:  `LIST "" "*"`,
		reply: `* LIST () "/" "INBOX" ("X-UNKNOWN" ")` + "\r\n" + "TAG OK LIST completed\r\n",
	})
	_, err := client.List("", "*", nil).Collect()
	if err == nil {
		t.Fatal("List().Collect() = nil, want an error")
	}
	if strings.Contains(err.Error(), "%!") || strings.HasSuffix(err.Error(), "<nil>") {
		t.Errorf("List().Collect() = %q, want the decoder's error, not a nil one", err)
	}
}
