package server

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ziembor/mailpit/internal/storage"
)

func TestJMAPChanges(t *testing.T) {
	ts, ids := jmapServer(t)

	currentState := func() string {
		t.Helper()
		_, args := jmapSet(t, ts.URL, `[["Email/get",{"accountId":"mailpit","ids":[]},"a"]]`)

		return args[0]["state"].(string)
	}
	changes := func(method, since, more string) (string, map[string]any) {
		t.Helper()
		names, args := jmapSet(t, ts.URL, `[["`+method+`/changes",{"accountId":"mailpit","sinceState":"`+since+`"`+more+`},"a"]]`)

		return names[0], args[0]
	}
	check := func(method, since string, wants ...string) {
		t.Helper()
		name, res := changes(method, since, "")
		if name != method+"/changes" {
			t.Fatalf("%s: %s", name, asJSON(res))
		}
		assertContains(t, res, wants...)
		if res["newState"] != currentState() {
			t.Errorf("%s: newState %s, want %s", method, res["newState"], currentState())
		}
	}

	start := currentState()
	check("Email", start, `"created":[]`, `"updated":[]`, `"destroyed":[]`, `"hasMoreChanges":false`)

	body := []byte("Subject: new\r\n\r\nbody\r\n")
	id, err := storage.Store(&body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.MarkRead([]string{ids[0], id}); err != nil {
		t.Fatal(err)
	}
	if err := storage.DeleteMessages([]string{ids[1]}); err != nil {
		t.Fatal(err)
	}

	check("Email", start, `"created":["`+id+`"]`, `"updated":["`+ids[0]+`"]`, `"destroyed":["`+ids[1]+`"]`)
	check("Thread", start, `"created":["t`+id+`"]`, `"updated":[]`, `"destroyed":["t`+ids[1]+`"]`)
	check("Mailbox", start, `"updated":["inbox"]`, `"updatedProperties":["totalEmails"`)
	check("EmailSubmission", start, `"created":[]`)
	check("Identity", start, `"updated":[]`)

	// a few at a time, ending at the same place
	seen, since := []string{}, start
	for range 10 {
		_, res := changes("Email", since, `,"maxChanges":1`)
		for _, k := range []string{"created", "updated", "destroyed"} {
			for _, v := range res[k].([]any) {
				seen = append(seen, k+" "+v.(string))
			}
		}
		since = res["newState"].(string)
		if res["hasMoreChanges"] != true {
			break
		}
	}
	// the new message is reported as created, and later as updated
	want := `["created ` + id + `","updated ` + ids[0] + `","updated ` + id + `","destroyed ` + ids[1] + `"]`
	if asJSON(seen) != want || since != currentState() {
		t.Errorf("got %s at %s, want %s at %s", asJSON(seen), since, want, currentState())
	}

	// drafts, which are in memory
	start = currentState()
	_, args := jmapSet(t, ts.URL, `[["Email/set",{"accountId":"mailpit","create":{
		"a":{"mailboxIds":{"drafts":true},"subject":"a"},
		"b":{"mailboxIds":{"drafts":true},"subject":"b"}
	}},"a"]]`)
	created := args[0]["created"].(map[string]any)
	a, b := created["a"].(map[string]any)["id"].(string), created["b"].(map[string]any)["id"].(string)
	check("Email", start, `"created":["`+a+`","`+b+`"]`)
	check("Mailbox", start, `"updated":["drafts"]`)

	before := currentState()
	jmapSet(t, ts.URL, `[["Email/set",{"accountId":"mailpit","update":{"`+a+`":{"mailboxIds":{"sent":true}}},"destroy":["`+b+`"]},"a"]]`)
	check("Email", before, `"updated":["`+a+`"]`, `"destroyed":["`+b+`"]`)
	check("Mailbox", before, `"updated":["drafts","sent"]`)
	// one which is created and destroyed is not mentioned
	check("Email", start, `"created":["`+a+`"]`, `"updated":[]`, `"destroyed":[]`)

	// moving it between two mailboxes cannot be reported one mailbox at a time
	if name, res := changes("Mailbox", before, `,"maxChanges":1`); name != "error" || res["type"] != "cannotCalculateChanges" {
		t.Errorf("unexpected %s %s", name, asJSON(res))
	}

	for since, more := range map[string]string{"nonsense": "", start + "9": "", start: `,"maxChanges":0`} {
		want := "cannotCalculateChanges"
		if more != "" {
			want = "invalidArguments"
		}
		if name, res := changes("Email", since, more); name != "error" || res["type"] != want {
			t.Errorf("%s%s: got %s %s, want %s", since, more, name, asJSON(res), want)
		}
	}
}

func TestJMAPEventSource(t *testing.T) {
	ts, _ := jmapServer(t)

	open := func(query, lastEventID string) (*http.Response, func() string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/jmap/eventsource?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("tester", "secret")
		// compression would hold events back
		req.Header.Set("Accept-Encoding", "gzip")
		if lastEventID != "" {
			req.Header.Set("Last-Event-ID", lastEventID)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })

		lines := bufio.NewReader(res.Body)
		// returns the next event, skipping comments
		return res, func() string {
			event := []string{}
			for {
				line, err := lines.ReadString('\n')
				if err != nil {
					return "closed"
				}
				line = strings.TrimRight(line, "\n")
				switch {
				case line == "" && len(event) > 0:
					return strings.Join(event, "\n")
				case line != "" && !strings.HasPrefix(line, ":"):
					event = append(event, line)
				}
			}
		}
	}

	res, next := open("types=*&closeafter=no&ping=0", "")
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" || res.Header.Get("Content-Encoding") != "" {
		t.Fatalf("unexpected response %d %v", res.StatusCode, res.Header)
	}
	_, once := open("types=Mailbox&closeafter=state", "")

	body := []byte("Subject: new\r\n\r\nbody\r\n")
	if _, err := storage.Store(&body, nil); err != nil {
		t.Fatal(err)
	}

	event := next()
	for _, want := range []string{"id: ", "event: state", `"@type":"StateChange"`, `"Email":`, `"EmailDelivery":`, `"Mailbox":`, `"Thread":`} {
		if !strings.Contains(event, want) {
			t.Errorf("missing %s in %q", want, event)
		}
	}
	if strings.Contains(event, "EmailSubmission") {
		t.Errorf("submissions have not changed: %q", event)
	}

	if got := once(); !strings.Contains(got, `"Mailbox":`) || strings.Contains(got, `"Email":`) {
		t.Errorf("unexpected filtered event %q", got)
	}
	if got := once(); got != "closed" {
		t.Errorf("not closed after the state: %q", got)
	}

	// reconnecting with an earlier state reports what was missed straight away
	id, _, _ := strings.Cut(strings.TrimPrefix(event, "id: "), "\n")
	if err := storage.DeleteAllMessages(); err != nil {
		t.Fatal(err)
	}
	_, missed := open("types=Email", id)
	if got := missed(); !strings.Contains(got, `"Email":`) {
		t.Errorf("unexpected event %q", got)
	}

	if res, _ := open("closeafter=maybe", ""); res.StatusCode != http.StatusBadRequest {
		t.Errorf("unexpected status %d", res.StatusCode)
	}
}
