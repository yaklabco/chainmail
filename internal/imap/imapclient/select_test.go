package imapclient_test

import (
	"testing"

	"github.com/yaklabco/chainmail/internal/imap"
)

func TestSelect(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateAuthenticated)
	t.Cleanup(func() { _ = client.Close() }) // a close error at test end changes nothing
	t.Cleanup(func() { _ = server.Close() }) // a close error at test end changes nothing

	data, err := client.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatalf("Select() = %v", err)
	} else if data.NumMessages != 1 {
		t.Errorf("SelectData.NumMessages = %v, want %v", data.NumMessages, 1)
	}
}
