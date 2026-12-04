package imapclient_test

import (
	"testing"

	"github.com/yaklabco/chainmail/internal/imap"
)

func TestIdle(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateSelected)
	t.Cleanup(func() { _ = client.Close() }) // a close error at test end changes nothing
	t.Cleanup(func() { _ = server.Close() }) // a close error at test end changes nothing

	idleCmd, err := client.Idle()
	if err != nil {
		t.Fatalf("Idle() = %v", err)
	}
	// TODO: test unilateral updates
	if err := idleCmd.Close(); err != nil {
		t.Errorf("Close() = %v", err)
	}
}

func TestIdle_closedConn(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateSelected)
	t.Cleanup(func() { _ = client.Close() }) // a close error at test end changes nothing
	t.Cleanup(func() { _ = server.Close() }) // a close error at test end changes nothing

	idleCmd, err := client.Idle()
	if err != nil {
		t.Fatalf("Idle() = %v", err)
	}
	defer func() { _ = idleCmd.Close() }() // the connection is already closed; Wait reports the failure

	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() = %v", err)
	}

	if err := idleCmd.Wait(); err == nil {
		t.Errorf("IdleCommand.Wait() = nil, want an error")
	}
}
