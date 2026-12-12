package jmap

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jhillyerd/enmime/v2"
	"github.com/ziembor/mailpit/internal/logger"
	"github.com/ziembor/mailpit/internal/storage"
)

const threadPrefix = "t"

var defaultEmailProperties = []string{
	"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt", "messageId", "inReplyTo",
	"references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt", "hasAttachment",
	"preview", "bodyValues", "textBody", "htmlBody", "attachments",
}

var defaultBodyProperties = []string{
	"partId", "blobId", "size", "name", "type", "charset", "disposition", "cid", "language", "location",
}

type emailGetArgs struct {
	AccountID           string    `json:"accountId"`
	IDs                 *[]string `json:"ids"`
	Properties          []string  `json:"properties"`
	BodyProperties      []string  `json:"bodyProperties"`
	FetchTextBodyValues bool      `json:"fetchTextBodyValues"`
	FetchHTMLBodyValues bool      `json:"fetchHTMLBodyValues"`
	FetchAllBodyValues  bool      `json:"fetchAllBodyValues"`
	MaxBodyValueBytes   int       `json:"maxBodyValueBytes"`
}

// emailGet returns the wanted emails. It never marks them as read, which is up to the client.
func emailGet(args []byte) (any, error) {
	a := emailGetArgs{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}
	if a.Properties == nil {
		a.Properties = defaultEmailProperties
	}
	if a.BodyProperties == nil {
		a.BodyProperties = defaultBodyProperties
	}
	if a.MaxBodyValueBytes < 0 {
		return nil, invalidArguments("maxBodyValueBytes cannot be negative")
	}
	for _, p := range a.BodyProperties {
		if p != "subParts" && !slices.Contains(defaultBodyProperties, p) {
			return nil, invalidArguments("unsupported body property " + p)
		}
	}

	current := state()

	var ids []string
	if a.IDs != nil {
		ids = *a.IDs
	} else {
		all, err := storage.QueryIDs(nil, nil)
		if err != nil {
			return nil, err
		}
		ids = all
		for _, i := range memory.emails("") {
			ids = append(ids, i.id)
		}
	}
	if len(ids) > maxObjectsInGet {
		return nil, fail("requestTooLarge", "too many emails, ask for fewer by id")
	}

	found, err := lookupEmails(ids)
	if err != nil {
		return nil, err
	}

	list := []json.RawMessage{}
	notFound := []string{}
	size := 0

	for _, id := range ids {
		e, ok := found[id]
		if !ok {
			notFound = append(notFound, id)
			continue
		}

		built, err := buildEmail(e, a)
		if err != nil {
			return nil, err
		}
		if built == nil {
			notFound = append(notFound, id)
			continue
		}

		b, err := json.Marshal(built)
		if err != nil {
			return nil, err
		}
		if size += len(b); size > maxResponseBytes {
			return nil, fail("requestTooLarge", "the emails are too large, ask for fewer at once")
		}
		list = append(list, b)
	}

	return object{
		"accountId": accountID,
		"state":     current,
		"list":      list,
		"notFound":  notFound,
	}, nil
}

// buildEmail returns the wanted properties of an email, or nil if it has been deleted
func buildEmail(m *email, a emailGetArgs) (object, error) {
	var (
		headers []header
		env     *enmime.Envelope
		body    *bodyParts
	)

	readHeaders := func() error {
		if headers != nil {
			return nil
		}
		raw, err := m.raw()
		if err != nil {
			return err
		}
		headers = parseHeaders(raw)

		return nil
	}

	readBody := func() error {
		if body != nil {
			return nil
		}
		e, err := m.envelope()
		if err != nil {
			return err
		}
		env = e
		body = structure(env.Root)

		return nil
	}

	missing := func(err error) (object, error) {
		logger.Log().Warnf("[jmap] cannot read message %s: %s", m.id, err.Error())
		return nil, nil
	}

	out := object{"id": m.id}

	for _, p := range a.Properties {
		switch p {
		case "id":
		case "blobId":
			out[p] = m.id
		case "threadId":
			out[p] = threadPrefix + m.id
		case "mailboxIds":
			out[p] = map[string]bool{m.mailbox: true}
		case "keywords":
			out[p] = m.keywords
			if m.keywords == nil {
				out[p] = map[string]bool{}
			}
		case "size":
			out[p] = m.size
		case "receivedAt":
			out[p] = m.received.UTC().Format(time.RFC3339)
		case "preview":
			out[p] = m.preview()
		case "headers":
			if err := readHeaders(); err != nil {
				return missing(err)
			}
			out[p] = headers
		case "bodyStructure", "textBody", "htmlBody", "attachments", "hasAttachment", "bodyValues":
			if err := readBody(); err != nil {
				return missing(err)
			}

			switch p {
			case "bodyStructure":
				out[p] = bodyPart(m.id, env.Root, a.BodyProperties, true)
			case "textBody":
				out[p] = bodyList(m.id, body.text, a.BodyProperties)
			case "htmlBody":
				out[p] = bodyList(m.id, body.html, a.BodyProperties)
			case "attachments":
				out[p] = bodyList(m.id, body.attachments, a.BodyProperties)
			case "hasAttachment":
				out[p] = slices.ContainsFunc(body.attachments, func(p *enmime.Part) bool { return p.Disposition != "inline" })
			case "bodyValues":
				out[p] = bodyValues(env.Root, body, a)
			}
		default:
			property := p
			if long, ok := convenienceHeaders[p]; ok {
				property = long
			} else if !strings.HasPrefix(p, "header:") {
				return nil, invalidArguments("unknown property " + p)
			}

			if err := readHeaders(); err != nil {
				return missing(err)
			}
			v, err := headerProperty(property, headers)
			if err != nil {
				return nil, err
			}
			out[p] = v
		}
	}

	return out, nil
}

// bodyParts are the parts of an email as RFC 8621 section 4.1.4 divides them
type bodyParts struct {
	text, html, attachments []*enmime.Part
}

func children(p *enmime.Part) []*enmime.Part {
	out := []*enmime.Part{}
	for c := p.FirstChild; c != nil; c = c.NextSibling {
		out = append(out, c)
	}

	return out
}

func contentType(p *enmime.Part) string {
	if p.ContentType == "" {
		return "text/plain"
	}

	return strings.ToLower(p.ContentType)
}

func isMultipart(p *enmime.Part) bool {
	return strings.HasPrefix(contentType(p), "multipart/")
}

func structure(root *enmime.Part) *bodyParts {
	out := &bodyParts{text: []*enmime.Part{}, html: []*enmime.Part{}, attachments: []*enmime.Part{}}
	if root != nil {
		walkStructure([]*enmime.Part{root}, "mixed", false, &out.html, &out.text, out)
	}

	return out
}

// walkStructure is the algorithm of RFC 8621 section 4.1.4. A nil htmlBody or textBody means that
// parts are no longer added to it.
func walkStructure(parts []*enmime.Part, multipartType string, inAlternative bool, htmlBody, textBody *[]*enmime.Part, out *bodyParts) {
	textLength, htmlLength := -1, -1
	if textBody != nil {
		textLength = len(*textBody)
	}
	if htmlBody != nil {
		htmlLength = len(*htmlBody)
	}
	for i, part := range parts {
		t := contentType(part)
		media := strings.HasPrefix(t, "image/") || strings.HasPrefix(t, "audio/") || strings.HasPrefix(t, "video/")
		inline := part.Disposition != "attachment" &&
			(t == "text/plain" || t == "text/html" || media) &&
			(i == 0 || (multipartType != "related" && (media || part.FileName == "")))

		switch {
		case isMultipart(part):
			sub := strings.TrimPrefix(t, "multipart/")
			walkStructure(children(part), sub, inAlternative || sub == "alternative", htmlBody, textBody, out)
		case inline:
			if multipartType == "alternative" {
				switch {
				case t == "text/plain" && textBody != nil:
					*textBody = append(*textBody, part)
				case t == "text/html" && htmlBody != nil:
					*htmlBody = append(*htmlBody, part)
				default:
					out.attachments = append(out.attachments, part)
				}
				continue
			}
			if inAlternative {
				if t == "text/plain" {
					htmlBody = nil
				}
				if t == "text/html" {
					textBody = nil
				}
			}
			if textBody != nil {
				*textBody = append(*textBody, part)
			}
			if htmlBody != nil {
				*htmlBody = append(*htmlBody, part)
			}
			if (textBody == nil || htmlBody == nil) && media {
				out.attachments = append(out.attachments, part)
			}
		default:
			out.attachments = append(out.attachments, part)
		}
	}

	if multipartType == "alternative" && textBody != nil && htmlBody != nil {
		// an alternative with only one of the two is used for both
		if textLength == len(*textBody) && htmlLength != len(*htmlBody) {
			*textBody = append(*textBody, (*htmlBody)[htmlLength:]...)
		} else if htmlLength == len(*htmlBody) && textLength != len(*textBody) {
			*htmlBody = append(*htmlBody, (*textBody)[textLength:]...)
		}
	}
}

func bodyList(id string, parts []*enmime.Part, properties []string) []object {
	out := []object{}
	for _, p := range parts {
		out = append(out, bodyPart(id, p, properties, false))
	}

	return out
}

// bodyPart returns the wanted properties of a part, with those of its parts if it is a tree
func bodyPart(id string, p *enmime.Part, properties []string, tree bool) object {
	optional := func(s string) any {
		if s == "" {
			return nil
		}

		return s
	}

	out := object{}
	for _, name := range properties {
		switch name {
		case "partId":
			if isMultipart(p) {
				out[name] = nil
			} else {
				out[name] = p.PartID
			}
		case "blobId":
			if isMultipart(p) {
				out[name] = nil
			} else {
				out[name] = partBlobID(id, p.PartID)
			}
		case "size":
			out[name] = len(p.Content)
		case "name":
			out[name] = optional(p.FileName)
		case "type":
			out[name] = contentType(p)
		case "charset":
			switch {
			case p.Charset != "":
				out[name] = p.Charset
			case strings.HasPrefix(contentType(p), "text/"):
				out[name] = "us-ascii"
			default:
				out[name] = nil
			}
		case "disposition":
			out[name] = optional(p.Disposition)
		case "cid":
			out[name] = optional(p.ContentID)
		case "language":
			out[name] = nil
			if v := p.Header.Get("Content-Language"); v != "" {
				languages := []string{}
				for l := range strings.SplitSeq(v, ",") {
					languages = append(languages, strings.TrimSpace(l))
				}
				out[name] = languages
			}
		case "location":
			out[name] = optional(p.Header.Get("Content-Location"))
		}
	}

	if tree && isMultipart(p) {
		subParts := []object{}
		for _, c := range children(p) {
			subParts = append(subParts, bodyPart(id, c, properties, true))
		}
		out["subParts"] = subParts
	}

	return out
}

func bodyValues(root *enmime.Part, body *bodyParts, a emailGetArgs) map[string]object {
	wanted := []*enmime.Part{}
	if a.FetchTextBodyValues {
		wanted = append(wanted, body.text...)
	}
	if a.FetchHTMLBodyValues {
		wanted = append(wanted, body.html...)
	}
	if a.FetchAllBodyValues {
		var walk func(p *enmime.Part)
		walk = func(p *enmime.Part) {
			wanted = append(wanted, p)
			for _, c := range children(p) {
				walk(c)
			}
		}
		if root != nil {
			walk(root)
		}
	}

	out := map[string]object{}
	for _, p := range wanted {
		if !strings.HasPrefix(contentType(p), "text/") {
			continue
		}

		value := strings.ReplaceAll(string(p.Content), "\r\n", "\n")
		problem := len(p.Errors) > 0 || !utf8.ValidString(value)
		value = strings.ToValidUTF8(value, "�")

		truncated := false
		if a.MaxBodyValueBytes > 0 && len(value) > a.MaxBodyValueBytes {
			end := a.MaxBodyValueBytes
			// a character is not cut in half
			for end > 0 && !utf8.RuneStart(value[end]) {
				end--
			}
			value, truncated = value[:end], true
		}

		out[p.PartID] = object{"value": value, "isEncodingProblem": problem, "isTruncated": truncated}
	}

	return out
}
