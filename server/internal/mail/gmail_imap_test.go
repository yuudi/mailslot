package mail

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

// Exercise go-imap's extension response parser and the second read-only session.
func gmailMetadataConn(t *testing.T, validity uint32, fetch string) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	server.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan struct{})
	t.Cleanup(func() {
		client.Close()
		<-done
	})
	go func() {
		defer close(done)
		defer server.Close()
		fmt.Fprint(server, "* OK [CAPABILITY IMAP4rev1 X-GM-EXT-1] ready\r\n")
		scanner := bufio.NewScanner(server)
		for scanner.Scan() {
			tag, cmd, _ := strings.Cut(scanner.Text(), " ")
			switch {
			case strings.HasPrefix(cmd, "LOGIN "):
			case cmd == `EXAMINE "[Gmail]/&YkBnCZCuTvY-"`:
				fmt.Fprintf(server, "* 1 EXISTS\r\n* OK [UIDVALIDITY %d] valid\r\n", validity)
			case cmd == "UID FETCH 1 (UID X-GM-MSGID X-GM-LABELS)":
				fmt.Fprint(server, fetch)
			case cmd == "LOGOUT":
				fmt.Fprint(server, "* BYE done\r\n")
				return
			default:
				t.Errorf("unexpected IMAP command %q", cmd)
				return
			}
			fmt.Fprintf(server, "%s OK success\r\n", tag)
		}
		t.Error("metadata connection closed without LOGOUT")
	}()
	return client
}

func TestGmailIMAPMetadata(t *testing.T) {
	const flags = "* 1 FETCH (UID 1 FLAGS (\\Seen))\r\n"
	for _, tc := range []struct {
		name     string
		validity uint32
		response string
		wantErr  error
		labels   []string
	}{
		{"empty labels and flags update", 7, flags + "* 1 FETCH (X-GM-LABELS () X-GM-MSGID 23 UID 1)\r\n", nil, nil},
		{"literal label", 7, "* 1 FETCH (UID 1 X-GM-LABELS ({6}\r\n项目) X-GM-MSGID 23)\r\n", nil, []string{"项目"}},
		{"UIDVALIDITY changed", 8, "", errUIDValidity, nil},
		{"missing message", 7, flags, errScan, nil},
		{"missing labels", 7, "* 1 FETCH (UID 1 X-GM-MSGID 23)\r\n", errGmailLabels, nil},
		{"invalid label", 7, "* 1 FETCH (UID 1 X-GM-LABELS ({1}\r\n\xff) X-GM-MSGID 23)\r\n", errGmailLabels, nil},
		{"invalid id", 7, "* 1 FETCH (UID 1 X-GM-LABELS () X-GM-MSGID private-id)\r\n" + flags, errGmailMessageID, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := gmailMetadataConn(t, tc.validity, tc.response)
			items := []candidate{{ref: imapRef{Folder: "[Gmail]/所有邮件", Validity: 7, UID: 1}}}
			err := new(imapProvider).gmailMetadata(t.Context(), conn, items, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if err == nil && (items[0].id != "23" || !slices.Equal(items[0].labels, tc.labels)) {
				t.Fatalf("unexpected metadata: %+v", items[0])
			}
		})
	}
}
