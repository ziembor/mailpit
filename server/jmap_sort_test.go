package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ziembor/mailpit/internal/storage"
)

func TestJMAPSorting(t *testing.T) {
	ts, ids := jmapServer(t)

	// the names of the senders sort the other way to their email addresses
	for _, m := range []string{
		"From: Zed <a@example.com>\r\nTo: Zed <a@example.com>\r\nSubject: z\r\n\r\nz\r\n",
		"From: Amy <z@example.com>\r\nTo: Amy <z@example.com>\r\nSubject: a\r\n\r\na\r\n",
	} {
		b := []byte(m)
		id, err := storage.Store(&b, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	zed, amy := ids[2], ids[3]

	order := func(method, args string) []string {
		t.Helper()
		names, res := jmapCall(t, ts, `[["`+method+`",{"accountId":"mailpit",`+args+`},"a"]]`)
		if names[0] == "error" {
			return []string{res[0]["type"].(string)}
		}
		out := []string{}
		for _, id := range res[0]["ids"].([]any) {
			out = append(out, id.(string))
		}

		return out
	}

	for _, property := range []string{"from", "to"} {
		got := order("Email/query", `"sort":[{"property":"`+property+`"}]`)
		positions := map[string]int{}
		for i, id := range got {
			positions[id] = i
		}
		if positions[amy] > positions[zed] {
			t.Errorf("%s is not sorted by name: %v", property, got)
		}
	}

	// a keyword which no message has leaves the order as it is
	if got, want := order("Email/query", `"sort":[{"property":"hasKeyword","keyword":"$flagged"}]`), order("Email/query", `"sort":[]`); asJSON(got) != asJSON(want) {
		t.Errorf("unexpected order %v, want %v", got, want)
	}

	for args, want := range map[string]string{
		`"sort":[{"property":"name"}]`:                          `["drafts","inbox","sent"]`,
		`"sort":[{"property":"name","isAscending":false}]`:      `["sent","inbox","drafts"]`,
		`"sort":[{"property":"sortOrder","isAscending":false}]`: `["sent","drafts","inbox"]`,
		`"sort":[{"property":"role"}]`:                          `["unsupportedSort"]`,
	} {
		if got := asJSON(order("Mailbox/query", args)); got != want {
			t.Errorf("%s: got %s, want %s", args, got, want)
		}
	}
}

func TestJMAPImportReceivedAt(t *testing.T) {
	ts, _ := jmapServer(t)

	_, data := jmapDo(t, http.MethodPost, ts.URL+"/jmap/upload/mailpit", "Subject: old\r\n\r\nbody\r\n", nil)
	upload := struct{ BlobID string }{}
	if err := json.Unmarshal(data, &upload); err != nil {
		t.Fatal(err)
	}

	_, args := jmapSet(t, ts.URL, `[
		["Email/import",{"accountId":"mailpit","emails":{
			"old":{"blobId":"`+upload.BlobID+`","mailboxIds":{"inbox":true},"receivedAt":"2020-01-02T03:04:05Z"},
			"gone":{"blobId":"missing","mailboxIds":{"inbox":true}}
		}},"a"],
		["Email/query",{"accountId":"mailpit","filter":{"before":"2021-01-01T00:00:00Z"}},"b"],
		["Email/get",{"accountId":"mailpit","#ids":{"resultOf":"b","name":"Email/query","path":"/ids"},"properties":["receivedAt"]},"c"]
	]`)

	assertContains(t, args[0]["notCreated"], `"invalidProperties"`, `["blobId"]`)
	assertContains(t, args[2], `"receivedAt":"2020-01-02T03:04:05Z"`)
}

// With no filter the drafts are included, in the order which is asked for
func TestJMAPQueryIncludesDrafts(t *testing.T) {
	ts, ids := jmapServer(t)

	_, args := jmapSet(t, ts.URL, `[["Email/set",{"accountId":"mailpit","create":{"d":{
		"mailboxIds":{"drafts":true},"from":[{"email":"a@example.com"}],"subject":"aardvark","receivedAt":"2000-01-02T03:04:05Z"
	}}},"a"]]`)
	draft := args[0]["created"].(map[string]any)["d"].(map[string]any)["id"].(string)

	query := func(args string) []any {
		t.Helper()
		_, res := jmapSet(t, ts.URL, `[["Email/query",{"accountId":"mailpit"`+args+`},"a"]]`)

		list, ok := res[0]["ids"].([]any)
		if !ok {
			t.Fatalf("%s: %s", args, asJSON(res))
		}

		return list
	}

	for _, filter := range []string{"", `,"filter":null`, `,"filter":{}`} {
		// it is the oldest, so comes last
		if got := query(filter); len(got) != len(ids)+1 || got[len(got)-1] != draft {
			t.Errorf("%q: unexpected %v", filter, got)
		}
	}
	for _, property := range []string{"subject", "from"} {
		if got := query(`,"sort":[{"property":"` + property + `"}]`); len(got) != len(ids)+1 || got[0] != draft {
			t.Errorf("by %s: unexpected %v", property, got)
		}
	}
	for _, property := range []string{"size", "to", "hasKeyword"} {
		if got := query(`,"sort":[{"property":"` + property + `","keyword":"$seen"}]`); len(got) != len(ids)+1 {
			t.Errorf("by %s: unexpected %v", property, got)
		}
	}

	// a search is of the Inbox only
	if got := query(`,"filter":{"subject":"aardvark"}`); len(got) != 0 {
		t.Errorf("unexpected %v", got)
	}
}
