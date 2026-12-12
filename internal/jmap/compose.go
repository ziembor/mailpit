package jmap

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/ziembor/mailpit/internal/shortuuid"
	"github.com/ziembor/mailpit/internal/tools"
)

// limits on the body of an email which is made
const (
	maxBodyParts = 100
	maxBodyDepth = 10
)

type partSpec struct {
	PartID      string     `json:"partId"`
	BlobID      string     `json:"blobId"`
	Type        string     `json:"type"`
	Charset     string     `json:"charset"`
	Disposition string     `json:"disposition"`
	Name        string     `json:"name"`
	CID         string     `json:"cid"`
	Location    string     `json:"location"`
	Language    []string   `json:"language"`
	Size        uint64     `json:"size"` // ignored
	SubParts    []partSpec `json:"subParts"`
}

type bodyValue struct {
	Value             string `json:"value"`
	IsEncodingProblem bool   `json:"isEncodingProblem"`
	IsTruncated       bool   `json:"isTruncated"`
}

type node struct {
	mediaType string
	params    map[string]string
	headers   textproto.MIMEHeader
	data      []byte
	children  []*node
}

type composer struct {
	values map[string]bodyValue
	parts  int
	size   int
}

func invalidProperties(properties ...string) *setError {
	return &setError{Type: "invalidProperties", Properties: properties}
}

// plain is whether a string can be in a header as it is
func plain(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// node makes a part, and its parts
func (c *composer) node(p partSpec, depth int) (*node, *setError) {
	if c.parts++; c.parts > maxBodyParts || depth > maxBodyDepth {
		return nil, &setError{Type: "tooLarge", Description: "the body has too many parts"}
	}

	mediaType := p.Type
	if mediaType == "" {
		mediaType = "text/plain"
		if p.SubParts != nil {
			mediaType = "multipart/mixed"
		}
	}
	mediaType, params, err := mime.ParseMediaType(mediaType)
	if err != nil || !plain(p.Name) || !plain(p.CID) || !plain(p.Location) || !plain(p.Charset) ||
		!plain(strings.Join(p.Language, "")) || strings.ContainsAny(p.CID, "<> ") {
		return nil, invalidProperties("bodyStructure")
	}

	n := &node{mediaType: mediaType, params: params, headers: textproto.MIMEHeader{}}

	if strings.HasPrefix(mediaType, "multipart/") {
		if p.PartID != "" || p.BlobID != "" || len(p.SubParts) == 0 {
			return nil, invalidProperties("subParts")
		}
		for _, s := range p.SubParts {
			child, serr := c.node(s, depth+1)
			if serr != nil {
				return nil, serr
			}
			n.children = append(n.children, child)
		}

		return n, nil
	}

	switch {
	case p.PartID != "" && p.BlobID == "":
		v, ok := c.values[p.PartID]
		if !ok || v.IsTruncated || v.IsEncodingProblem || !strings.HasPrefix(mediaType, "text/") || p.Charset != "" {
			return nil, invalidProperties("bodyValues")
		}
		n.data = []byte(v.Value)
		n.params["charset"] = "utf-8"
	case p.BlobID != "" && p.PartID == "":
		data, ok := blob(p.BlobID)
		if !ok {
			return nil, &setError{Type: "blobNotFound", NotFound: []string{p.BlobID}}
		}
		n.data = data
		if p.Charset != "" {
			n.params["charset"] = p.Charset
		}
	default:
		return nil, invalidProperties("partId", "blobId")
	}

	// the same blob can be used many times
	if c.size += len(n.data); c.size > UploadLimit() {
		return nil, &setError{Type: "tooLarge"}
	}

	disposition := p.Disposition
	if disposition == "" && p.Name != "" {
		disposition = "attachment"
	}
	if disposition != "" {
		params := map[string]string{}
		if p.Name != "" {
			params["filename"] = p.Name
			n.params["name"] = p.Name
		}
		formatted := mime.FormatMediaType(disposition, params)
		if formatted == "" {
			return nil, invalidProperties("disposition")
		}
		n.headers.Set("Content-Disposition", formatted)
	}
	if p.CID != "" {
		n.headers.Set("Content-ID", "<"+p.CID+">")
	}
	if p.Location != "" {
		n.headers.Set("Content-Location", p.Location)
	}
	if len(p.Language) > 0 {
		n.headers.Set("Content-Language", strings.Join(p.Language, ", "))
	}

	return n, nil
}

// encode returns the MIME headers and the encoded content of a part
func (n *node) encode() (textproto.MIMEHeader, []byte, error) {
	h := n.headers
	body := &bytes.Buffer{}

	switch {
	case len(n.children) > 0:
		w := multipart.NewWriter(body)
		for _, c := range n.children {
			childHeader, data, err := c.encode()
			if err != nil {
				return nil, nil, err
			}
			part, err := w.CreatePart(childHeader)
			if err != nil {
				return nil, nil, err
			}
			if _, err := part.Write(data); err != nil {
				return nil, nil, err
			}
		}
		if err := w.Close(); err != nil {
			return nil, nil, err
		}
		n.params["boundary"] = w.Boundary()
	case strings.HasPrefix(n.mediaType, "text/"):
		h.Set("Content-Transfer-Encoding", "quoted-printable")
		w := quotedprintable.NewWriter(body)
		if _, err := w.Write(n.data); err != nil {
			return nil, nil, err
		}
		if err := w.Close(); err != nil {
			return nil, nil, err
		}
	case strings.HasPrefix(n.mediaType, "message/"):
		// these may not be encoded
		h.Set("Content-Transfer-Encoding", "8bit")
		body.Write(n.data)
	default:
		h.Set("Content-Transfer-Encoding", "base64")
		encoded := base64.StdEncoding.EncodeToString(n.data)
		for len(encoded) > 76 {
			body.WriteString(encoded[:76] + "\r\n")
			encoded = encoded[76:]
		}
		body.WriteString(encoded)
	}

	h.Set("Content-Type", mime.FormatMediaType(n.mediaType, n.params))

	return h, body.Bytes(), nil
}

// body returns the root of the body from either bodyStructure, or textBody, htmlBody and attachments
func (c *composer) body(structure *partSpec, text, html, attachments []partSpec) (*node, *setError) {
	if structure != nil {
		if text != nil || html != nil || attachments != nil {
			return nil, invalidProperties("bodyStructure")
		}

		return c.node(*structure, 1)
	}

	single := func(parts []partSpec, mediaType, property string) (*node, *setError) {
		if parts == nil {
			return nil, nil
		}
		if len(parts) != 1 || (parts[0].Type != "" && parts[0].Type != mediaType) {
			return nil, invalidProperties(property)
		}
		parts[0].Type = mediaType

		return c.node(parts[0], 1)
	}

	textNode, serr := single(text, "text/plain", "textBody")
	if serr != nil {
		return nil, serr
	}
	htmlNode, serr := single(html, "text/html", "htmlBody")
	if serr != nil {
		return nil, serr
	}

	multi := func(subtype string, children []*node) *node {
		return &node{mediaType: "multipart/" + subtype, params: map[string]string{}, headers: textproto.MIMEHeader{}, children: children}
	}

	related, mixed := []*node{}, []*node{}
	for _, a := range attachments {
		n, serr := c.node(a, 2)
		if serr != nil {
			return nil, serr
		}
		if htmlNode != nil && a.Disposition == "inline" && a.CID != "" {
			related = append(related, n)
		} else {
			if a.Disposition == "" {
				n.headers.Set("Content-Disposition", mime.FormatMediaType("attachment", filename(a.Name)))
			}
			mixed = append(mixed, n)
		}
	}
	if len(related) > 0 {
		htmlNode = multi("related", append([]*node{htmlNode}, related...))
	}

	var root *node
	switch {
	case textNode != nil && htmlNode != nil:
		root = multi("alternative", []*node{textNode, htmlNode})
	case textNode != nil:
		root = textNode
	case htmlNode != nil:
		root = htmlNode
	}

	if len(mixed) > 0 {
		if root != nil {
			mixed = append([]*node{root}, mixed...)
		}
		root = multi("mixed", mixed)
	}
	if root == nil {
		root = &node{mediaType: "text/plain", params: map[string]string{"charset": "utf-8"}, headers: textproto.MIMEHeader{}}
	}

	return root, nil
}

func filename(name string) map[string]string {
	if name == "" {
		return nil
	}

	return map[string]string{"filename": name}
}

// fold breaks a long header value at its spaces
func fold(s string) string {
	const width = 76

	var b strings.Builder
	line := 0
	for n, word := range strings.Split(s, " ") {
		if n > 0 {
			if line+len(word) >= width && word != "" {
				b.WriteString("\r\n")
				line = 0
			}
			b.WriteByte(' ')
			line++
		}
		b.WriteString(word)
		line += len(word)
	}

	return b.String()
}

func addressHeader(raw json.RawMessage) (string, bool) {
	list := []struct {
		Name  *string `json:"name"`
		Email string  `json:"email"`
	}{}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", false
	}

	out := []string{}
	for _, a := range list {
		name := ""
		if a.Name != nil {
			name = *a.Name
		}
		if !plain(name) || !validAddress(a.Email) {
			return "", false
		}
		formatted := (&mail.Address{Name: name, Address: a.Email}).String()
		out = append(out, formatted)
	}

	return strings.Join(out, ",\r\n "), true
}

// validAddress is whether it is an email address and nothing else
func validAddress(s string) bool {
	if !plain(s) {
		return false
	}
	a, err := mail.ParseAddress(s)

	return err == nil && a.Name == "" && (a.Address == s || tools.EnvelopeAddress(a) == s)
}

var headerProperties = []struct{ property, name, form string }{
	{"sender", "Sender", "addresses"},
	{"from", "From", "addresses"},
	{"to", "To", "addresses"},
	{"cc", "Cc", "addresses"},
	{"bcc", "Bcc", "addresses"},
	{"replyTo", "Reply-To", "addresses"},
	{"subject", "Subject", "text"},
	{"sentAt", "Date", "date"},
	{"messageId", "Message-ID", "ids"},
	{"inReplyTo", "In-Reply-To", "ids"},
	{"references", "References", "ids"},
}

// compose makes the message of an Email creation object, without the properties which are not part
// of the message
func compose(properties map[string]json.RawMessage) ([]byte, *setError) {
	headers := []header{}
	seen := map[string]bool{}
	add := func(name, value, property string) *setError {
		key := strings.ToLower(name)
		if seen[key] {
			return invalidProperties(property)
		}
		seen[key] = true
		headers = append(headers, header{Name: name, Value: value})

		return nil
	}

	for _, h := range headerProperties {
		raw, ok := properties[h.property]
		if !ok || string(raw) == "null" {
			continue
		}

		value := ""
		switch h.form {
		case "addresses":
			if value, ok = addressHeader(raw); !ok {
				return nil, invalidProperties(h.property)
			}
		case "text":
			s := ""
			if err := json.Unmarshal(raw, &s); err != nil || !plain(s) {
				return nil, invalidProperties(h.property)
			}
			value = fold(mime.QEncoding.Encode("utf-8", s))
		case "date":
			t := time.Time{}
			if err := json.Unmarshal(raw, &t); err != nil {
				return nil, invalidProperties(h.property)
			}
			value = t.Format(time.RFC1123Z)
		case "ids":
			ids := []string{}
			if err := json.Unmarshal(raw, &ids); err != nil {
				return nil, invalidProperties(h.property)
			}
			for i, id := range ids {
				if !plain(id) || strings.ContainsAny(id, "<> ") {
					return nil, invalidProperties(h.property)
				}
				ids[i] = "<" + id + ">"
			}
			value = strings.Join(ids, "\r\n ")
		}

		if value != "" {
			if serr := add(h.name, value, h.property); serr != nil {
				return nil, serr
			}
		}
	}

	var structure *partSpec
	var text, html, attachments []partSpec
	c := &composer{values: map[string]bodyValue{}}

	names := []string{}
	for name := range properties {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		var target any
		switch name {
		case "mailboxIds", "keywords", "receivedAt":
			continue
		case "bodyStructure":
			target = &structure
		case "textBody":
			target = &text
		case "htmlBody":
			target = &html
		case "attachments":
			target = &attachments
		case "bodyValues":
			target = &c.values
		default:
			if slices.ContainsFunc(headerProperties, func(h struct{ property, name, form string }) bool { return h.property == name }) {
				continue
			}

			// header:{name}[:asRaw|asText]
			parts := strings.Split(name, ":")
			value := ""
			if len(parts) < 2 || len(parts) > 3 || parts[0] != "header" || !validHeaderName(parts[1]) ||
				json.Unmarshal(properties[name], &value) != nil {
				return nil, invalidProperties(name)
			}
			switch {
			case len(parts) == 2 || parts[2] == "asRaw":
				// the only line breaks are those of folding
				unfolded := strings.ReplaceAll(strings.ReplaceAll(value, "\r\n ", " "), "\r\n\t", " ")
				if !plain(strings.ReplaceAll(unfolded, "\t", " ")) {
					return nil, invalidProperties(name)
				}
				value = strings.TrimPrefix(value, " ")
			case parts[2] == "asText" && plain(value):
				value = fold(mime.QEncoding.Encode("utf-8", value))
			default:
				return nil, invalidProperties(name)
			}
			if serr := add(parts[1], value, name); serr != nil {
				return nil, serr
			}

			continue
		}

		d := json.NewDecoder(bytes.NewReader(properties[name]))
		d.DisallowUnknownFields()
		if err := d.Decode(target); err != nil {
			return nil, invalidProperties(name)
		}
	}

	root, serr := c.body(structure, text, html, attachments)
	if serr != nil {
		return nil, serr
	}
	mimeHeader, body, err := root.encode()
	if err != nil {
		return nil, &setError{Type: "invalidProperties", Description: err.Error()}
	}

	if !seen["date"] {
		headers = append(headers, header{Name: "Date", Value: time.Now().Format(time.RFC1123Z)})
	}
	if !seen["message-id"] {
		headers = append(headers, header{Name: "Message-ID", Value: "<" + shortuuid.New() + "@mailpit>"})
	}
	headers = append(headers, header{Name: "MIME-Version", Value: "1.0"})
	keys := []string{}
	for k := range mimeHeader {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		headers = append(headers, header{Name: k, Value: mimeHeader.Get(k)})
	}

	out := &bytes.Buffer{}
	for _, h := range headers {
		out.WriteString(h.Name + ": " + h.Value + "\r\n")
	}
	out.WriteString("\r\n")
	out.Write(body)

	return out.Bytes(), nil
}

// validHeaderName is whether a header can be set by the client. The content headers are those of
// the body, which is set by its own properties.
func validHeaderName(s string) bool {
	if s == "" || strings.HasPrefix(strings.ToLower(s), "content-") || strings.EqualFold(s, "MIME-Version") {
		return false
	}

	return !strings.ContainsFunc(s, func(r rune) bool { return r < 33 || r > 126 || r == ':' })
}
