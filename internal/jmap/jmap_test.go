package jmap

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ziembor/mailpit/internal/mimeparser"
)

// the example of RFC 8621 section 4.1.4
func TestStructure(t *testing.T) {
	part := func(contentType, disposition, name string) string {
		return "Content-Type: " + contentType + "\r\nContent-Disposition: " + disposition + "\r\n\r\n" + name + "\r\n"
	}
	multi := func(subtype, boundary string, parts ...string) string {
		out := "Content-Type: multipart/" + subtype + "; boundary=" + boundary + "\r\n\r\n"
		for _, p := range parts {
			out += "--" + boundary + "\r\n" + p
		}

		return out + "--" + boundary + "--\r\n"
	}

	message := multi("mixed", "a",
		part("text/plain", "inline", "A"),
		multi("mixed", "b",
			multi("alternative", "c",
				multi("mixed", "d",
					part("text/plain", "inline", "B"),
					part("image/jpeg", "inline", "C"),
					part("text/plain", "inline", "D"),
				),
				multi("related", "e",
					part("text/html", "inline", "E"),
					part("image/jpeg", "inline", "F"),
				),
			),
			part("image/jpeg", "attachment", "G"),
			part("application/x-excel", "inline", "H"),
			part("message/rfc822", "inline", "J"),
		),
		part("text/plain", "inline", "K"),
	)

	env, err := mimeparser.New().ReadEnvelope(strings.NewReader(message))
	if err != nil {
		t.Fatal(err)
	}

	got := structure(env.Root)

	for name, test := range map[string]struct {
		parts []string
		want  string
	}{
		"textBody":    {contents(got, "text"), "ABCDK"},
		"htmlBody":    {contents(got, "html"), "AEK"},
		"attachments": {contents(got, "attachments"), "CFGHJ"},
	} {
		if joined := strings.Join(test.parts, ""); joined != test.want {
			t.Errorf("%s: got %s, want %s", name, joined, test.want)
		}
	}
}

func contents(b *bodyParts, list string) []string {
	parts := b.text
	switch list {
	case "html":
		parts = b.html
	case "attachments":
		parts = b.attachments
	}

	out := []string{}
	for _, p := range parts {
		out = append(out, strings.TrimSpace(string(p.Content)))
	}

	return out
}

func TestPointer(t *testing.T) {
	var v any
	if err := json.Unmarshal([]byte(`{"list":[{"ids":["a","b"]},{"ids":["c"]}],"a/b":1}`), &v); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		"/list/*/ids": `["a","b","c"]`,
		"/list/1/ids": `["c"]`,
		"/a~1b":       `1`,
		"/missing":    "",
		"/list/9":     "",
		"list":        "",
	} {
		got := ""
		if res, ok := pointer(v, path); ok {
			b, _ := json.Marshal(res)
			got = string(b)
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

func TestHeaderProperty(t *testing.T) {
	headers := parseHeaders([]byte("Subject: =?utf-8?q?caf=C3=A9?=\r\n and more\r\nX-A: 1\nX-A: 2\r\n\r\nX-A: body\r\n"))

	for property, want := range map[string]string{
		"header:subject:asText": `"café and more"`,
		"header:X-A":            `" 2"`,
		"header:X-A:asText:all": `["1","2"]`,
		"header:Missing":        `null`,
		"header:Missing:all":    `[]`,
	} {
		v, err := headerProperty(property, headers)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(v)
		if string(b) != want {
			t.Errorf("%s: got %s, want %s", property, b, want)
		}
	}

	if _, err := headerProperty("header:X-A:asNothing", headers); err == nil {
		t.Error("an unknown form was accepted")
	}
}

func TestRemoveHeader(t *testing.T) {
	got := string(removeHeader([]byte("A: 1\r\nBCC : a@b\r\n c@d\r\nB: 2\r\nbcc: e@f\r\n\r\nBcc: body\r\n"), "Bcc"))
	if want := "A: 1\r\nB: 2\r\n\r\nBcc: body\r\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestMemoryLimits(t *testing.T) {
	items, ttl := maxItems, itemTTL
	defer func() { maxItems, itemTTL = items, ttl }()
	maxItems = 2

	s := &memoryStore{}
	first := s.add(uploadPrefix, item{data: []byte("1")})
	second := s.add(uploadPrefix, item{data: []byte("22")})
	third := s.add(uploadPrefix, item{data: []byte("333")})

	if _, ok := s.get(first.id); ok {
		t.Error("the oldest was kept")
	}
	if _, ok := s.get(second.id); !ok || s.bytes != 5 {
		t.Errorf("unexpected store of %d bytes", s.bytes)
	}

	itemTTL = 0
	if _, ok := s.get(third.id); ok || s.bytes != 0 {
		t.Error("expired items were kept")
	}
}
