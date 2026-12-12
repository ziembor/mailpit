package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/ziembor/mailpit/config"
	"github.com/ziembor/mailpit/internal/storage"
)

// jmapSet makes the method calls, including submission, and returns the responses as JSON
func jmapSet(t *testing.T, url, calls string) (names []string, args []map[string]any) {
	t.Helper()

	body := `{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:ietf:params:jmap:submission"],"methodCalls":` + calls + `}`
	res, data := jmapDo(t, http.MethodPost, url+"/jmap/api", body, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, data)
	}

	out := struct{ MethodResponses [][]json.RawMessage }{}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	for _, r := range out.MethodResponses {
		var name string
		a := map[string]any{}
		if json.Unmarshal(r[0], &name) != nil || json.Unmarshal(r[1], &a) != nil {
			t.Fatalf("bad response: %s", data)
		}
		names = append(names, name)
		args = append(args, a)
	}

	return names, args
}

func assertContains(t *testing.T, v any, wants ...string) {
	t.Helper()

	got := asJSON(v)
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s: %s", want, got)
		}
	}
}

func TestJMAPSubmit(t *testing.T) {
	ts, _ := jmapServer(t)

	res, data := jmapDo(t, http.MethodPost, ts.URL+"/jmap/upload/mailpit", strings.Repeat("x", 6<<20), map[string]string{"Content-Type": "text/plain"})
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("upload %d: %.300s", res.StatusCode, data)
	}
	upload := struct{ BlobID string }{}
	if err := json.Unmarshal(data, &upload); err != nil {
		t.Fatal(err)
	}

	before := storage.CountTotal()

	_, args := jmapSet(t, ts.URL, `[
		["Email/set",{"accountId":"mailpit","create":{"d":{
			"mailboxIds":{"drafts":true},"keywords":{"$draft":true},
			"from":[{"name":"Zoë","email":"me@example.com"}],
			"to":[{"name":null,"email":"to@example.com"}],
			"bcc":[{"email":"secret@example.com"}],
			"subject":"Grüße from JMAP","header:X-Tags:asText":"jmap",
			"textBody":[{"partId":"t"}],"htmlBody":[{"partId":"h"}],
			"attachments":[{"blobId":"`+upload.BlobID+`","type":"text/plain","name":"ünicode.txt"}],
			"bodyValues":{"t":{"value":"line one\nline two"},"h":{"value":"<p>hi</p>"}}
		}}},"a"],
		["Email/get",{"accountId":"mailpit","ids":["#nope"]},"x"],
		["Email/query",{"accountId":"mailpit","filter":{"inMailbox":"drafts"}},"b"],
		["Email/get",{"accountId":"mailpit","#ids":{"resultOf":"b","name":"Email/query","path":"/ids"},"fetchTextBodyValues":true,
			"properties":["subject","from","keywords","mailboxIds","textBody","attachments","bodyValues"]},"c"]
	]`)

	if len(args[0]["notCreated"].(map[string]any)) != 0 {
		t.Fatalf("not created: %s", asJSON(args[0]))
	}
	assertContains(t, args[3], `"subject":"Grüße from JMAP"`, `"name":"Zoë"`, `"$draft":true`, `"drafts":true`, `line one\nline two`, `"name":"ünicode.txt"`)
	if storage.CountTotal() != before {
		t.Fatal("a draft was captured")
	}
	draft := args[0]["created"].(map[string]any)["d"].(map[string]any)["id"].(string)

	names, args := jmapSet(t, ts.URL, `[
		["Identity/get",{"accountId":"mailpit","ids":null},"i"],
		["EmailSubmission/set",{"accountId":"mailpit",
			"create":{"s":{"identityId":"default","emailId":"`+draft+`"}},
			"onSuccessUpdateEmail":{"#s":{"mailboxIds/drafts":null,"mailboxIds/sent":true,"keywords/$draft":null}}},"a"],
		["Email/get",{"accountId":"mailpit","ids":["`+draft+`"],"properties":["mailboxIds","keywords"]},"b"]
	]`)

	if names[1] != "EmailSubmission/set" || names[2] != "Email/set" {
		t.Fatalf("unexpected responses %v: %s", names, asJSON(args))
	}
	assertContains(t, args[1], `"undoStatus":"final"`)
	assertContains(t, args[3], `"mailboxIds":{"sent":true}`, `"keywords":{}`)

	if storage.CountTotal() != before+1 {
		t.Fatalf("expected one captured message, have %d more", storage.CountTotal()-before)
	}

	ids, err := storage.QueryIDs(&storage.Filter{Subject: "Grüße"}, nil)
	if err != nil || len(ids) != 1 {
		t.Fatalf("captured message not found: %v %v", ids, err)
	}
	m, err := storage.GetMessage(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if m.Username != "tester" || len(m.Bcc) != 1 || m.Bcc[0].Address != "secret@example.com" ||
		len(m.Attachments) != 1 || m.Attachments[0].Size != 6<<20 || !strings.Contains(m.HTML, "<p>hi</p>") || asJSON(m.Tags) != `["jmap"]` {
		t.Errorf("unexpected message: user=%s bcc=%v attachments=%d tags=%v", m.Username, m.Bcc, len(m.Attachments), m.Tags)
	}
}

func TestJMAPSetAndImport(t *testing.T) {
	ts, ids := jmapServer(t)

	_, data := jmapDo(t, http.MethodPost, ts.URL+"/jmap/upload/mailpit", "Subject: imported\r\nFrom: i@example.com\r\n\r\nbody\r\n", nil)
	upload := struct{ BlobID string }{}
	if err := json.Unmarshal(data, &upload); err != nil {
		t.Fatal(err)
	}

	names, args := jmapSet(t, ts.URL, `[
		["Email/import",{"accountId":"mailpit","emails":{
			"in":{"blobId":"`+upload.BlobID+`","mailboxIds":{"inbox":true},"keywords":{"$seen":true}},
			"bad":{"blobId":"missing","mailboxIds":{"inbox":true}}
		}},"a"],
		["Email/set",{"accountId":"mailpit",
			"update":{
				"`+ids[0]+`":{"keywords/$seen":true},
				"`+ids[1]+`":{"keywords/$flagged":true},
				"missing":{"keywords/$seen":true}
			}},"b"],
		["Email/set",{"accountId":"mailpit","destroy":["`+ids[1]+`","missing"]},"c"],
		["Email/set",{"accountId":"mailpit","ifInState":"old","destroy":["`+ids[0]+`"]},"d"],
		["Email/set",{"accountId":"mailpit","create":{
			"two":{"mailboxIds":{"drafts":true,"sent":true}},
			"injected":{"mailboxIds":{"drafts":true},"subject":"a\r\nBcc: x@example.com"},
			"raw":{"mailboxIds":{"drafts":true},"header:X-A":"a\r\nBcc: x@example.com"}
		}},"e"],
		["Mailbox/get",{"accountId":"mailpit"},"f"]
	]`)

	assertContains(t, args[0], `"in":{"blobId"`, `"bad":{"properties":["blobId"],"type":"invalidProperties"}`)
	assertContains(t, args[1], `"`+ids[0]+`":null`, `"invalidProperties"`, `"notFound"`)
	assertContains(t, args[2]["destroyed"], ids[1])
	assertContains(t, args[2]["notDestroyed"], "missing")
	if names[3] != "error" || args[3]["type"] != "stateMismatch" {
		t.Errorf("expected a state mismatch: %s", asJSON(args[3]))
	}
	if len(args[4]["notCreated"].(map[string]any)) != 3 {
		t.Errorf("invalid emails were created: %s", asJSON(args[4]))
	}
	assertContains(t, args[5], `"id":"inbox"`, `"id":"drafts"`, `"id":"sent"`)

	if storage.CountTotal() != 2 || storage.CountUnread() != 0 {
		t.Errorf("expected 2 read messages, have %d with %d unread", storage.CountTotal(), storage.CountUnread())
	}
}

func TestJMAPSubmitRefused(t *testing.T) {
	ts, ids := jmapServer(t)

	submit := func(envelope string) map[string]any {
		t.Helper()
		_, args := jmapSet(t, ts.URL, `[["EmailSubmission/set",{"accountId":"mailpit","create":{"s":{"identityId":"default","emailId":"`+ids[0]+`"`+envelope+`}}},"a"]]`)

		return args[0]
	}

	assertContains(t, submit(`,"envelope":{"mailFrom":{"email":"a@example.com"},"rcptTo":[]}`), "noRecipients")
	assertContains(t, submit(`,"envelope":{"mailFrom":{"email":"a@example.com"},"rcptTo":[{"email":"a@b.com\r\nRCPT"}]}`), "invalidRecipients")
	assertContains(t, submit(`,"envelope":{"mailFrom":{"email":""},"rcptTo":[{"email":"b@example.com"}]}`), "forbiddenMailFrom")

	config.SMTPAllowedRecipientsRegexp = regexp.MustCompile(`@allowed\.test$`)
	defer func() { config.SMTPAllowedRecipientsRegexp = nil }()
	assertContains(t, submit(""), "invalidRecipients", "jane@example.com")
	config.SMTPAllowedRecipientsRegexp = nil

	config.DemoMode = true
	defer func() { config.DemoMode = false }()
	assertContains(t, submit(""), "forbiddenToSend")

	if storage.CountTotal() != 2 {
		t.Errorf("refused submissions were captured: %d messages", storage.CountTotal())
	}

	res, _ := jmapDo(t, http.MethodPost, ts.URL+"/jmap/upload/mailpit", "x", map[string]string{"Origin": "https://evil.example"})
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("upload from another origin: %d", res.StatusCode)
	}
}
