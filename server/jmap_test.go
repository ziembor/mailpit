package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziembor/mailpit/internal/auth"
	"github.com/ziembor/mailpit/internal/storage"
)

const jmapTestMessage = "From: =?utf-8?q?J=C3=BCrgen?= <jurgen@example.com>\r\n" +
	"To: Jane <jane@example.com>\r\n" +
	"Subject: JMAP test\r\n" +
	"Message-ID: <jmap-1@example.com>\r\n" +
	"Date: Fri, 11 Dec 2026 10:00:00 +0100\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=x\r\n" +
	"\r\n" +
	"--x\r\n" +
	"Content-Type: multipart/alternative; boundary=y\r\n" +
	"\r\n" +
	"--y\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"plain body\r\n" +
	"--y\r\n" +
	"Content-Type: text/html; charset=utf-8\r\n" +
	"\r\n" +
	"<p>html body</p>\r\n" +
	"--y--\r\n" +
	"--x\r\n" +
	"Content-Type: text/html\r\n" +
	"Content-Disposition: attachment; filename=page.html\r\n" +
	"\r\n" +
	"<script>alert(1)</script>\r\n" +
	"--x--\r\n"

func jmapServer(t *testing.T) (*httptest.Server, []string) {
	t.Helper()
	setup()

	if err := auth.SetJMAPAuth("tester:secret"); err != nil {
		t.Fatal(err)
	}

	ids := []string{}
	for _, m := range []string{
		jmapTestMessage,
		"From: other@example.com\r\nTo: bob@example.com\r\nSubject: second\r\n\r\nnothing to see\r\n",
	} {
		b := []byte(m)
		id, err := storage.Store(&b, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}

	ts := httptest.NewServer(apiRoutes())
	t.Cleanup(func() {
		ts.Close()
		auth.JMAPCredentials = nil
		storage.Close()
	})

	// drafts and sent emails outlive a server, so remove those of other tests
	for _, mailbox := range []string{"drafts", "sent"} {
		jmapSet(t, ts.URL, `[
			["Email/query",{"accountId":"mailpit","filter":{"inMailbox":"`+mailbox+`"}},"q"],
			["Email/set",{"accountId":"mailpit","#destroy":{"resultOf":"q","name":"Email/query","path":"/ids"}},"a"]
		]`)
	}

	return ts, ids
}

func jmapDo(t *testing.T, method, url, body string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()

	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("tester", "secret")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()

	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	return res, data
}

// jmapCall makes the method calls and returns the name and arguments of each response
func jmapCall(t *testing.T, ts *httptest.Server, calls string) (names []string, args []map[string]any) {
	t.Helper()

	body := `{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],"methodCalls":` + calls + `}`
	res, data := jmapDo(t, http.MethodPost, ts.URL+"/jmap/api", body, nil)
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
		if err := json.Unmarshal(r[0], &name); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(r[1], &a); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
		args = append(args, a)
	}

	return names, args
}

func asJSON(v any) string {
	b := &bytes.Buffer{}
	e := json.NewEncoder(b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)

	return strings.TrimSpace(b.String())
}

func TestJMAPRead(t *testing.T) {
	ts, ids := jmapServer(t)

	res, data := jmapDo(t, http.MethodGet, ts.URL+"/.well-known/jmap", "", nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(data), `"apiUrl":"`+ts.URL+`/jmap/api"`) {
		t.Fatalf("unexpected session %d: %s", res.StatusCode, data)
	}

	_, state, _ := storage.ChangeLogPosition()

	names, args := jmapCall(t, ts, `[
		["Mailbox/get",{"accountId":"mailpit","ids":null},"a"],
		["Email/query",{"accountId":"mailpit","filter":{"inMailbox":"inbox","from":"JÜRGEN"},"calculateTotal":true},"b"],
		["Email/get",{"accountId":"mailpit","#ids":{"resultOf":"b","name":"Email/query","path":"/ids"},"fetchAllBodyValues":true,
			"properties":["subject","from","sentAt","messageId","keywords","hasAttachment","textBody","htmlBody","attachments","bodyValues","threadId","header:To:asRaw"]},"c"],
		["Thread/get",{"accountId":"mailpit","#ids":{"resultOf":"c","name":"Email/get","path":"/list/*/threadId"}},"d"]
	]`)

	for i, want := range []string{"Mailbox/get", "Email/query", "Email/get", "Thread/get"} {
		if names[i] != want {
			t.Fatalf("response %d is %s: %s", i, names[i], asJSON(args[i]))
		}
	}

	mailbox := args[0]["list"].([]any)[0].(map[string]any)
	if mailbox["totalEmails"] != 2.0 || mailbox["unreadEmails"] != 2.0 {
		t.Errorf("unexpected mailbox: %s", asJSON(mailbox))
	}

	if asJSON(args[1]["ids"]) != `["`+ids[0]+`"]` || args[1]["total"] != 1.0 {
		t.Fatalf("unexpected query result: %s", asJSON(args[1]))
	}

	email := args[2]["list"].([]any)[0].(map[string]any)
	got := asJSON(email)
	for _, want := range []string{
		`"subject":"JMAP test"`,
		`"from":[{"email":"jurgen@example.com","name":"Jürgen"}]`,
		`"sentAt":"2026-12-11T10:00:00+01:00"`,
		`"messageId":["jmap-1@example.com"]`,
		`"keywords":{}`,
		`"hasAttachment":true`,
		`"header:To:asRaw":" Jane <jane@example.com>"`,
		`"value":"plain body"`,
		`"value":"<p>html body</p>"`,
		`"name":"page.html"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("email is missing %s: %s", want, got)
		}
	}
	for property, want := range map[string]string{"textBody": "text/plain", "htmlBody": "text/html"} {
		parts := email[property].([]any)
		if len(parts) != 1 || parts[0].(map[string]any)["type"] != want {
			t.Errorf("unexpected %s: %s", property, asJSON(parts))
		}
	}

	if len(args[3]["list"].([]any)) != 1 {
		t.Errorf("unexpected threads: %s", asJSON(args[3]))
	}

	// reading does not mark as read, and changes nothing
	if _, now, _ := storage.ChangeLogPosition(); storage.CountUnread() != 2 || now != state {
		t.Error("reading the message changed it")
	}

	// a part and the whole message can be downloaded, and are never displayed by a browser
	blobID := email["attachments"].([]any)[0].(map[string]any)["blobId"].(string)
	res, data = jmapDo(t, http.MethodGet, ts.URL+"/jmap/download/mailpit/"+blobID+"/page.html?type=text/html", "", nil)
	if res.StatusCode != http.StatusOK || string(data) != "<script>alert(1)</script>" {
		t.Errorf("unexpected part %d: %q", res.StatusCode, data)
	}
	if !strings.HasPrefix(res.Header.Get("Content-Disposition"), "attachment") || !strings.Contains(res.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("unsafe download headers: %v", res.Header)
	}
	res, data = jmapDo(t, http.MethodGet, ts.URL+"/jmap/download/mailpit/"+ids[0]+"/a.eml", "", nil)
	if res.StatusCode != http.StatusOK || !bytes.Contains(data, []byte("Subject: JMAP test")) {
		t.Errorf("unexpected message %d: %q", res.StatusCode, data)
	}
}

func TestJMAPQueryAndErrors(t *testing.T) {
	ts, ids := jmapServer(t)

	if err := storage.MarkRead([]string{ids[1]}); err != nil {
		t.Fatal(err)
	}

	query := func(args string) string {
		t.Helper()
		names, res := jmapCall(t, ts, `[["Email/query",{"accountId":"mailpit",`+args+`},"a"]]`)
		if names[0] == "error" {
			return res[0]["type"].(string)
		}

		return asJSON(res[0]["ids"])
	}

	first, second := `["`+ids[0]+`"]`, `["`+ids[1]+`"]`
	bySubject := `["` + ids[0] + `","` + ids[1] + `"]`

	for args, want := range map[string]string{
		`"filter":{"hasKeyword":"$seen"}`:                                                      second,
		`"filter":{"notKeyword":"$Seen"}`:                                                      first,
		`"filter":{"hasKeyword":"$flagged"}`:                                                   `[]`,
		`"filter":{"inMailbox":"other"}`:                                                       `[]`,
		`"filter":{"text":"nothing to see"}`:                                                   second,
		`"filter":{"subject":"jmap","to":"jane"}`:                                              first,
		`"filter":{"hasAttachment":true}`:                                                      first,
		`"filter":{"before":"2000-01-01T00:00:00Z"}`:                                           `[]`,
		`"filter":{"operator":"NOT","conditions":[{"from":"jurgen"}]}`:                         second,
		`"filter":{"operator":"OR","conditions":[{"subject":"zzz"},{"subject":"second"}]}`:     second,
		`"sort":[{"property":"subject"}]`:                                                      bySubject,
		`"sort":[{"property":"subject"}],"position":-1`:                                        second,
		`"sort":[{"property":"subject"}],"anchor":"` + ids[0] + `","anchorOffset":1,"limit":5`: second,
		`"filter":{"header":["message-id"]}`:                                                   first,
		`"filter":{"header":["Subject","SECOND"]}`:                                             second,
		`"filter":{"header":["From","Jürgen"]}`:                                                first,
		`"filter":{"header":["X-Test"]}`:                                                       `[]`,
		`"filter":{"header":["Subject","nothing to see"]}`:                                     `[]`,
		`"filter":{"operator":"NOT","conditions":[{"header":["Message-ID"]}]}`:                 second,
		`"filter":{"operator":"OR","conditions":[{"header":["Message-ID"]},{"subject":"second"}]},"sort":[{"property":"subject"}]`: bySubject,
		`"filter":{"header":["Subject"],"hasKeyword":"$seen"}`:                                                                     second,
		`"filter":{"header":[]}`:         "invalidArguments",
		`"filter":{"header":["a:b"]}`:    "invalidArguments",
		`"filter":{"nonsense":1}`:        "unsupportedFilter",
		`"sort":[{"property":"sentAt"}]`: "unsupportedSort",
		`"anchor":"missing"`:             "anchorNotFound",
		`"limit":-1`:                     "invalidArguments",
		`"nonsense":true`:                "invalidArguments",
	} {
		if got := query(args); got != want {
			t.Errorf("%s: got %s, want %s", args, got, want)
		}
	}

	names, args := jmapCall(t, ts, `[
		["Core/echo",{"hello":true},"a"],
		["Email/get",{"accountId":"other","ids":[]},"b"],
		["Email/get",{"accountId":"mailpit","ids":["missing"]},"c"],
		["Mailbox/set",{"accountId":"mailpit"},"d"],
		["Email/changes",{"accountId":"mailpit","sinceState":"old"},"e"],
		["Email/get",{"accountId":"mailpit","#ids":{"resultOf":"zz","name":"Email/query","path":"/ids"}},"f"]
	]`)
	got := asJSON([]any{names, args})
	for _, want := range []string{`"hello":true`, "accountNotFound", `"notFound":["missing"]`, "unknownMethod", "cannotCalculateChanges", "invalidResultReference"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s: %s", want, got)
		}
	}
}

func TestJMAPSecurity(t *testing.T) {
	ts, ids := jmapServer(t)

	echo := `{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Core/echo",{},"a"]]}`

	for _, path := range []string{"/.well-known/jmap", "/jmap/session", "/jmap/download/mailpit/" + ids[0] + "/a"} {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without credentials: %d", path, res.StatusCode)
		}
	}

	for name, test := range map[string]struct {
		body     string
		headers  map[string]string
		status   int
		contains string
	}{
		"wrong password":  {echo, map[string]string{"Authorization": "Basic dGVzdGVyOm5v"}, 401, ""},
		"form post":       {echo, map[string]string{"Content-Type": "text/plain"}, 400, "notJSON"},
		"navigation":      {echo, map[string]string{"Sec-Fetch-Mode": "navigate"}, 403, ""},
		"other origin":    {echo, map[string]string{"Origin": "https://evil.example"}, 403, ""},
		"not JSON":        {"{", nil, 400, "notJSON"},
		"not a request":   {"{}", nil, 400, "notRequest"},
		"unknown feature": {`{"using":["urn:x"],"methodCalls":[]}`, nil, 400, "unknownCapability"},
		"too large":       {`{"x":"` + strings.Repeat("a", 6<<20) + `"}`, nil, 400, "maxSizeRequest"},
	} {
		res, data := jmapDo(t, http.MethodPost, ts.URL+"/jmap/api", test.body, test.headers)
		if res.StatusCode != test.status || !strings.Contains(string(data), test.contains) {
			t.Errorf("%s: got %d %.200s", name, res.StatusCode, data)
		}
	}

	// calls which each double the previous result are stopped before they use all of the memory
	calls := []string{`["Core/echo",{"v":"` + strings.Repeat("a", 1<<20) + `"},"0"]`}
	for i := 1; i < 16; i++ {
		ref := `{"resultOf":"` + asJSON(i-1) + `","name":"Core/echo","path":""}`
		calls = append(calls, `["Core/echo",{"#a":`+ref+`,"#b":`+ref+`},"`+asJSON(i)+`"]`)
	}
	_, args := jmapCall(t, ts, "["+strings.Join(calls, ",")+"]")
	if !strings.Contains(asJSON(args), "requestTooLarge") {
		t.Error("result references are not limited")
	}
}

func TestJMAPDisabled(t *testing.T) {
	setup()
	defer storage.Close()

	ts := httptest.NewServer(apiRoutes())
	defer ts.Close()

	for _, path := range []string{"/.well-known/jmap", "/jmap/session"} {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
}
