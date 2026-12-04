package imapclient_test

import (
	"testing"
	"time"

	"github.com/yaklabco/chainmail/internal/imap"
)

// TestClient_Closed tests that the Closed() channel is closed when the
// connection is explicitly closed via Close().
func TestClient_Closed(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateAuthenticated)
	t.Cleanup(func() { _ = server.Close() }) // a close error at test end changes nothing

	closedCh := client.Closed()
	if closedCh == nil {
		t.Fatal("Closed() returned nil channel")
	}

	select {
	case <-closedCh:
		t.Fatal("Closed() channel closed before calling Close()")
	default: // Expected
	}

	if err := client.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}

	select {
	case <-closedCh:
		t.Log("Closed() channel properly closed after Close()")
	case <-time.After(2 * time.Second):
		t.Fatal("Closed() channel not closed after Close()")
	}
}
