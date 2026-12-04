package imapclient_test

import (
	"bufio"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/yaklabco/chainmail/internal/imap"
	"github.com/yaklabco/chainmail/internal/imap/imapclient"
)

// scriptStep is one command the scripted server expects, without its tag,
// and the reply it sends. Every "TAG" in reply becomes the command's tag.
type scriptStep struct {
	want  string
	reply string
}

// newScriptedClient connects a client to a server that plays steps in order.
// Commands are compared byte for byte, so these tests pin the wire format.
func newScriptedClient(t *testing.T, steps ...scriptStep) *imapclient.Client {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = serverConn.Close() }() // a close error at test end changes nothing
		r := bufio.NewReader(serverConn)
		if _, err := io.WriteString(serverConn, "* OK [CAPABILITY IMAP4rev1 LITERAL+ X-GM-EXT-1 PREVIEW] ready\r\n"); err != nil {
			t.Errorf("writing greeting: %v", err)
			return
		}
		for _, step := range steps {
			cmd, err := readScriptedCommand(r)
			if err != nil {
				t.Errorf("reading command: %v", err)
				return
			}
			tag, rest, _ := strings.Cut(cmd, " ")
			if rest != step.want {
				t.Errorf("command = %q, want %q", rest, step.want)
				return
			}
			if _, err := io.WriteString(serverConn, strings.ReplaceAll(step.reply, "TAG", tag)); err != nil {
				t.Errorf("writing reply: %v", err)
				return
			}
		}
	}()
	client := imapclient.New(clientConn, nil)
	t.Cleanup(func() {
		_ = client.Close() // a close error at test end changes nothing
		<-done
	})
	if err := client.WaitGreeting(); err != nil {
		t.Fatalf("WaitGreeting() = %v", err)
	}
	return client
}

// readScriptedCommand reads one command line, following non-synchronizing
// literals ({n+}) so a command that carries one comes back whole.
func readScriptedCommand(r *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		line = strings.TrimSuffix(line, "\r\n")
		b.WriteString(line)
		n, ok := literalLength(line)
		if !ok {
			return b.String(), nil
		}
		lit := make([]byte, n)
		if _, err := io.ReadFull(r, lit); err != nil {
			return "", err
		}
		b.WriteString("\r\n")
		b.Write(lit)
	}
}

// literalLength reports the size of the non-synchronizing literal ({n+}) that
// ends line, and false when line does not end with one.
func literalLength(line string) (int, bool) {
	open := strings.LastIndexByte(line, '{')
	if open < 0 || !strings.HasSuffix(line, "+}") {
		return 0, false
	}
	n, err := strconv.Atoi(line[open+1 : len(line)-2])
	return n, err == nil
}

const (
	testGmailMsgID    = 1278455344230334865
	testGmailThreadID = 1266894439832287888
)

func TestSearchGmailRaw(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want:  `UID SEARCH X-GM-RAW "from:alex has:attachment"`,
		reply: "* SEARCH 4 9\r\nTAG OK SEARCH completed\r\n",
	})
	data, err := client.UIDSearch(&imap.SearchCriteria{GmailRaw: []string{"from:alex has:attachment"}}, nil).Wait()
	if err != nil {
		t.Fatalf("UIDSearch().Wait() = %v", err)
	}
	if got, want := data.AllUIDs(), []imap.UID{4, 9}; !reflect.DeepEqual(got, want) {
		t.Errorf("AllUIDs() = %v, want %v", got, want)
	}
}

func TestSearchGmailIDs(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want:  "UID SEARCH UID 1:41 X-GM-MSGID 1278455344230334865 X-GM-THRID 1266894439832287888",
		reply: "* SEARCH 7\r\nTAG OK SEARCH completed\r\n",
	})
	var uids imap.UIDSet
	uids.AddRange(1, 41)
	criteria := &imap.SearchCriteria{
		UID:           []imap.UIDSet{uids},
		GmailMsgID:    []uint64{testGmailMsgID},
		GmailThreadID: []uint64{testGmailThreadID},
	}
	data, err := client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		t.Fatalf("UIDSearch().Wait() = %v", err)
	}
	if got, want := data.AllUIDs(), []imap.UID{7}; !reflect.DeepEqual(got, want) {
		t.Errorf("AllUIDs() = %v, want %v", got, want)
	}
}

func TestSearchGmailRawUTF8(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want:  "UID SEARCH CHARSET UTF-8 X-GM-RAW {5+}\r\ncafé",
		reply: "* SEARCH\r\nTAG OK SEARCH completed\r\n",
	})
	if _, err := client.UIDSearch(&imap.SearchCriteria{GmailRaw: []string{"café"}}, nil).Wait(); err != nil {
		t.Fatalf("UIDSearch().Wait() = %v", err)
	}
}

func TestFetchGmail(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want: "UID FETCH 7 (UID X-GM-MSGID X-GM-THRID X-GM-LABELS)",
		reply: `* 1 FETCH (UID 7 X-GM-MSGID 1278455344230334865 X-GM-THRID 1266894439832287888 X-GM-LABELS (\Inbox "\\Important" "Work/Q3" "&AMk-t&AOk-"))` + "\r\n" +
			"TAG OK FETCH completed\r\n",
	})
	options := &imap.FetchOptions{GmailMsgID: true, GmailThreadID: true, GmailLabels: true}
	msgs, err := client.Fetch(imap.UIDSetNum(7), options).Collect()
	if err != nil {
		t.Fatalf("Fetch().Collect() = %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	m := msgs[0]
	if m.UID != 7 || m.GmailMsgID != testGmailMsgID || m.GmailThreadID != testGmailThreadID {
		t.Errorf("UID, X-GM-MSGID, X-GM-THRID = %d, %d, %d", m.UID, m.GmailMsgID, m.GmailThreadID)
	}
	if want := []string{`\Inbox`, `\Important`, "Work/Q3", "Été"}; !reflect.DeepEqual(m.GmailLabels, want) {
		t.Errorf("GmailLabels = %q, want %q", m.GmailLabels, want)
	}
}

func TestFetchPreview(t *testing.T) {
	client := newScriptedClient(t,
		scriptStep{
			want:  "UID FETCH 7 (UID PREVIEW)",
			reply: "* 1 FETCH (UID 7 PREVIEW \"Are we still on for Thursday?\")\r\nTAG OK FETCH completed\r\n",
		},
		scriptStep{
			want:  "UID FETCH 8 (UID PREVIEW)",
			reply: "* 2 FETCH (UID 8 PREVIEW NIL)\r\nTAG OK FETCH completed\r\n",
		},
	)
	msgs, err := client.Fetch(imap.UIDSetNum(7), &imap.FetchOptions{Preview: true}).Collect()
	if err != nil {
		t.Fatalf("Fetch(7).Collect() = %v", err)
	}
	if len(msgs) != 1 || msgs[0].Preview == nil || *msgs[0].Preview != "Are we still on for Thursday?" {
		t.Errorf("preview of 7 = %#v", msgs)
	}
	msgs, err = client.Fetch(imap.UIDSetNum(8), &imap.FetchOptions{Preview: true}).Collect()
	if err != nil {
		t.Fatalf("Fetch(8).Collect() = %v", err)
	}
	if len(msgs) != 1 || msgs[0].Preview != nil {
		t.Errorf("preview of 8 = %#v, want nil for NIL", msgs)
	}
}

func TestStoreGmailLabels(t *testing.T) {
	tests := []struct {
		name  string
		store imap.StoreGmailLabels
		want  string
	}{
		{
			name:  "add",
			store: imap.StoreGmailLabels{Op: imap.StoreFlagsAdd, Labels: []string{`\Important`, "Work Stuff", "Work/Q3", "Été"}},
			want:  `UID STORE 7 +X-GM-LABELS (\Important "Work Stuff" "Work/Q3" "&AMk-t&AOk-")`,
		},
		{
			name:  "del silent",
			store: imap.StoreGmailLabels{Op: imap.StoreFlagsDel, Silent: true, Labels: []string{`\Inbox`}},
			want:  `UID STORE 7 -X-GM-LABELS.SILENT (\Inbox)`,
		},
		{
			name:  "set empty",
			store: imap.StoreGmailLabels{Op: imap.StoreFlagsSet},
			want:  `UID STORE 7 X-GM-LABELS ()`,
		},
		{
			name:  "inbox",
			store: imap.StoreGmailLabels{Op: imap.StoreFlagsSet, Labels: []string{"inbox"}},
			want:  `UID STORE 7 X-GM-LABELS (INBOX)`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reply := "TAG OK STORE completed\r\n"
			if !tt.store.Silent {
				reply = `* 1 FETCH (UID 7 X-GM-LABELS (\Important "Work Stuff"))` + "\r\n" + reply
			}
			client := newScriptedClient(t, scriptStep{want: tt.want, reply: reply})
			msgs, err := client.StoreGmailLabels(imap.UIDSetNum(7), &tt.store, nil).Collect()
			if err != nil {
				t.Fatalf("StoreGmailLabels().Collect() = %v", err)
			}
			if tt.store.Silent {
				if len(msgs) != 0 {
					t.Errorf("got %d messages, want 0", len(msgs))
				}
				return
			}
			if len(msgs) != 1 {
				t.Fatalf("got %d messages, want 1", len(msgs))
			}
			if want := []string{`\Important`, "Work Stuff"}; msgs[0].UID != 7 || !reflect.DeepEqual(msgs[0].GmailLabels, want) {
				t.Errorf("UID, GmailLabels = %d, %q, want 7, %q", msgs[0].UID, msgs[0].GmailLabels, want)
			}
		})
	}
}

func TestStoreGmailLabelsUnchangedSince(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want:  `STORE 2:3 (UNCHANGEDSINCE 42) +X-GM-LABELS.SILENT ("Work")`,
		reply: "TAG OK STORE completed\r\n",
	})
	store := &imap.StoreGmailLabels{Op: imap.StoreFlagsAdd, Silent: true, Labels: []string{"Work"}}
	options := &imap.StoreOptions{UnchangedSince: 42}
	var seqSet imap.SeqSet
	seqSet.AddRange(2, 3)
	if err := client.StoreGmailLabels(seqSet, store, options).Close(); err != nil {
		t.Fatalf("StoreGmailLabels().Close() = %v", err)
	}
}

// Gmail describes some attached messages as a basic part: it leaves out the
// envelope, body structure and line count RFC 3501 requires after a
// MESSAGE/RFC822 part's size, and sends the extension data in their place.
// The client reads such a part as a single part with no MessageRFC822 and
// keeps reading the answer, instead of failing it and the connection.
func TestFetchGmailMessageRFC822WithoutEnvelope(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want: "UID FETCH 7:8 (UID BODYSTRUCTURE)",
		reply: `* 1 FETCH (UID 7 BODYSTRUCTURE (("TEXT" "PLAIN" ("CHARSET" "us-ascii") NIL NIL "7BIT" 3640 73 NIL NIL NIL)` +
			`("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 71499 NIL ("ATTACHMENT" NIL) NIL) "MIXED" ("BOUNDARY" "b1") NIL NIL))` + "\r\n" +
			`* 2 FETCH (UID 8 BODYSTRUCTURE ("TEXT" "PLAIN" ("CHARSET" "us-ascii") NIL NIL "7BIT" 12 1 NIL NIL NIL))` + "\r\n" +
			"TAG OK FETCH completed\r\n",
	})
	options := &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}
	msgs, err := client.Fetch(imap.UIDSet{imap.UIDRange{Start: 7, Stop: 8}}, options).Collect()
	if err != nil {
		t.Fatalf("Fetch().Collect() = %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
	mp, ok := msgs[0].BodyStructure.(*imap.BodyStructureMultiPart)
	if !ok || len(mp.Children) != 2 {
		t.Fatalf("BodyStructure of 7 = %#v, want a multipart of two", msgs[0].BodyStructure)
	}
	att, ok := mp.Children[1].(*imap.BodyStructureSinglePart)
	if !ok {
		t.Fatalf("second part = %#v, want a single part", mp.Children[1])
	}
	if att.Type != "MESSAGE" || att.Subtype != "RFC822" || att.Size != 71499 || att.MessageRFC822 != nil {
		t.Errorf("attached message = %s/%s size %d MessageRFC822 %#v", att.Type, att.Subtype, att.Size, att.MessageRFC822)
	}
	if att.Extended == nil || att.Extended.Disposition == nil || !strings.EqualFold(att.Extended.Disposition.Value, "attachment") {
		t.Errorf("attached message extension = %#v, want disposition attachment", att.Extended)
	}
	if mp.Subtype != "MIXED" {
		t.Errorf("multipart subtype = %q, want MIXED", mp.Subtype)
	}
	if msgs[1].UID != 8 {
		t.Errorf("second message UID = %d, want 8", msgs[1].UID)
	}
}

// A MESSAGE/RFC822 part in the standard form, with the envelope, body
// structure and line count after its size, still reads them.
func TestFetchMessageRFC822WithEnvelope(t *testing.T) {
	client := newScriptedClient(t, scriptStep{
		want: "UID FETCH 7 (UID BODYSTRUCTURE)",
		reply: `* 1 FETCH (UID 7 BODYSTRUCTURE ("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 342 ` +
			`("Mon, 24 Aug 2015 09:20:11 +0200" "inner" (("A" NIL "a" "example.com")) NIL NIL NIL NIL NIL NIL "<inner@x>") ` +
			`("TEXT" "PLAIN" ("CHARSET" "us-ascii") NIL NIL "7BIT" 12 1 NIL NIL NIL) 9 NIL ("ATTACHMENT" NIL) NIL))` + "\r\n" +
			"TAG OK FETCH completed\r\n",
	})
	options := &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}
	msgs, err := client.Fetch(imap.UIDSetNum(7), options).Collect()
	if err != nil {
		t.Fatalf("Fetch().Collect() = %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	sp, ok := msgs[0].BodyStructure.(*imap.BodyStructureSinglePart)
	if !ok {
		t.Fatalf("BodyStructure = %#v, want a single part", msgs[0].BodyStructure)
	}
	msg := sp.MessageRFC822
	if msg == nil || msg.Envelope == nil || msg.Envelope.Subject != "inner" || msg.NumLines != 9 {
		t.Fatalf("MessageRFC822 = %#v, want the inner envelope and 9 lines", msg)
	}
	if inner, ok := msg.BodyStructure.(*imap.BodyStructureSinglePart); !ok || inner.Subtype != "PLAIN" {
		t.Errorf("inner body structure = %#v, want TEXT/PLAIN", msg.BodyStructure)
	}
	if sp.Extended == nil || sp.Extended.Disposition == nil || !strings.EqualFold(sp.Extended.Disposition.Value, "attachment") {
		t.Errorf("extension = %#v, want disposition attachment", sp.Extended)
	}
}
