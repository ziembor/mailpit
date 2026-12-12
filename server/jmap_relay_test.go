package server

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ziembor/mailpit/config"
	"github.com/ziembor/mailpit/internal/storage"
)

// smtpReceived is what an SMTP server was sent
type smtpReceived struct {
	rcpt []string // RCPT TO arguments
	data string
}

// smtpUpstream is an SMTP server which reports every message which it is sent
func smtpUpstream(t *testing.T) (int, <-chan smtpReceived) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	ch := make(chan smtpReceived, 10)

	serve := func(c net.Conn) {
		defer func() { _ = c.Close() }()

		write := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
		r := bufio.NewReader(c)
		got := smtpReceived{}

		write("220 fake")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			switch cmd := strings.TrimSpace(line); {
			case strings.HasPrefix(strings.ToUpper(cmd), "RCPT TO:"):
				got.rcpt = append(got.rcpt, cmd[len("RCPT TO:"):])
				write("250 ok")
			case strings.EqualFold(cmd, "DATA"):
				write("354 go ahead")
				data := strings.Builder{}
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if l == ".\r\n" {
						break
					}
					data.WriteString(l)
				}
				got.data = data.String()
				ch <- got
				write("250 queued")
			case strings.EqualFold(cmd, "QUIT"):
				write("221 bye")
				return
			default:
				write("250 ok")
			}
		}
	}

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, ch
}

// A recipient in the Bcc is sent the message, but the message which is relayed or forwarded must
// not name them, as the other recipients would see it.
func TestJMAPSubmitBccNotLeaked(t *testing.T) {
	ts, _ := jmapServer(t)

	relayPort, relayed := smtpUpstream(t)
	forwardPort, forwarded := smtpUpstream(t)

	origRelay, origRelayAll, origForward := config.SMTPRelayConfig, config.SMTPRelayAll, config.SMTPForwardConfig
	t.Cleanup(func() {
		config.SMTPRelayConfig, config.SMTPRelayAll, config.SMTPForwardConfig = origRelay, origRelayAll, origForward
	})
	config.SMTPRelayConfig = config.SMTPRelayConfigStruct{Host: "127.0.0.1", Port: relayPort}
	config.SMTPRelayAll = true
	config.SMTPForwardConfig = config.SMTPForwardConfigStruct{Host: "127.0.0.1", Port: forwardPort, To: "archive@example.com"}

	// a message which another client wrote, with the header written less usually
	raw := "From: me@example.com\r\nTo: to@example.com\r\nbcc : hidden@example.com,\r\n\tsecret@example.com\r\n" +
		"Subject: imported\r\nBCC: third@example.com\r\n\r\nbody\r\n"
	_, data := jmapDo(t, http.MethodPost, ts.URL+"/jmap/upload/mailpit", raw, nil)
	upload := struct{ BlobID string }{}
	if err := json.Unmarshal(data, &upload); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, create string
		bcc          []string
	}{
		{
			"composed",
			`["Email/set",{"accountId":"mailpit","create":{"d":{
				"mailboxIds":{"drafts":true},"keywords":{"$draft":true},
				"from":[{"email":"me@example.com"}],"to":[{"email":"to@example.com"}],
				"bcc":[{"email":"hidden@example.com"},{"name":"Secret","email":"secret@example.com"}],
				"subject":"composed","textBody":[{"partId":"t"}],"bodyValues":{"t":{"value":"body"}}
			}}},"a"]`,
			[]string{"hidden@example.com", "secret@example.com"},
		},
		{
			"imported",
			`["Email/import",{"accountId":"mailpit","emails":{"d":{
				"blobId":"` + upload.BlobID + `","mailboxIds":{"drafts":true},"keywords":{"$draft":true}
			}}},"a"]`,
			[]string{"hidden@example.com", "secret@example.com", "third@example.com"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := storage.CountTotal()

			names, args := jmapSet(t, ts.URL, `[`+tc.create+`,
				["EmailSubmission/set",{"accountId":"mailpit","create":{"s":{"identityId":"default","emailId":"#d"}}},"b"]
			]`)
			if names[1] != "EmailSubmission/set" || args[1]["created"].(map[string]any)["s"] == nil {
				t.Fatalf("not submitted: %s", asJSON(args))
			}

			// the message is sent before the request is answered
			for _, upstream := range []struct {
				name string
				ch   <-chan smtpReceived
				rcpt []string
			}{
				{"relayed", relayed, append([]string{"to@example.com"}, tc.bcc...)},
				{"forwarded", forwarded, []string{"archive@example.com"}},
			} {
				if len(upstream.ch) != 1 {
					t.Fatalf("%s %d messages, want 1", upstream.name, len(upstream.ch))
				}
				got := <-upstream.ch

				for i, r := range got.rcpt {
					got.rcpt[i] = strings.Trim(r, "<>")
				}
				slices.Sort(got.rcpt)
				slices.Sort(upstream.rcpt)
				if !slices.Equal(got.rcpt, upstream.rcpt) {
					t.Errorf("%s to %v, want %v", upstream.name, got.rcpt, upstream.rcpt)
				}

				if !strings.Contains(got.data, "to@example.com") {
					t.Errorf("%s without its headers: %q", upstream.name, got.data)
				}
				lower := strings.ToLower(got.data)
				for _, leak := range append([]string{"bcc"}, tc.bcc...) {
					if strings.Contains(lower, leak) {
						t.Errorf("%s message has %q: %q", upstream.name, leak, got.data)
					}
				}
			}

			if storage.CountTotal() != before+1 {
				t.Fatalf("expected one captured message, have %d more", storage.CountTotal()-before)
			}
		})
	}
}
