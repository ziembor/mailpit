package jmap

import (
	"bytes"
	"io"
	"mime"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"golang.org/x/text/encoding/ianaindex"
)

// header is a header field as it is in the message
type header struct {
	Name  string `json:"name"`
	Value string `json:"value"` // the raw form, folding included
}

// parseHeaders returns the header fields of a raw message, in order
func parseHeaders(raw []byte) []header {
	headers := []header{}

	for len(raw) > 0 {
		var line []byte
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			line, raw = raw[:i], raw[i+1:]
		} else {
			line, raw = raw, nil
		}
		line = bytes.TrimSuffix(line, []byte("\r"))

		if len(line) == 0 {
			break
		}

		if (line[0] == ' ' || line[0] == '\t') && len(headers) > 0 {
			headers[len(headers)-1].Value += "\r\n" + string(line)
			continue
		}

		name, value, ok := strings.Cut(string(line), ":")
		if !ok {
			continue
		}
		headers = append(headers, header{Name: strings.TrimRight(name, " \t"), Value: value})
	}

	for i := range headers {
		headers[i].Value = strings.ToValidUTF8(headers[i].Value, "�")
	}

	return headers
}

var wordDecoder = &mime.WordDecoder{
	CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
		enc, err := ianaindex.MIME.Encoding(charset)
		if err != nil || enc == nil {
			return input, nil
		}

		return enc.NewDecoder().Reader(input), nil
	},
}

var (
	bracketedRe = regexp.MustCompile(`<([^<>]*)>`)
	foldRe      = regexp.MustCompile(`\r?\n`)
)

func asText(raw string) string {
	s := strings.TrimLeft(foldRe.ReplaceAllString(raw, ""), " \t")

	if decoded, err := wordDecoder.DecodeHeader(s); err == nil {
		s = decoded
	}

	return strings.ToValidUTF8(s, "�")
}

type address struct {
	Name  *string `json:"name"`
	Email string  `json:"email"`
}

func asAddresses(raw string) []address {
	out := []address{}
	s := strings.TrimSpace(foldRe.ReplaceAllString(raw, ""))
	if s == "" {
		return out
	}

	parser := mail.AddressParser{WordDecoder: wordDecoder}
	list, err := parser.ParseList(s)
	if err != nil {
		// the best which can be done with an address which cannot be parsed
		return append(out, address{Email: asText(s)})
	}

	for _, a := range list {
		item := address{Email: a.Address}
		if a.Name != "" {
			name := a.Name
			item.Name = &name
		}
		out = append(out, item)
	}

	return out
}

// asBracketed returns what is between each pair of angle brackets, or nil if there are none
func asBracketed(raw string) []string {
	var out []string
	for _, m := range bracketedRe.FindAllStringSubmatch(foldRe.ReplaceAllString(raw, ""), -1) {
		if v := strings.TrimSpace(m[1]); v != "" {
			out = append(out, v)
		}
	}

	return out
}

// asDate returns the date, or nil if it cannot be parsed
func asDate(raw string) any {
	d, err := mail.ParseDate(strings.TrimSpace(foldRe.ReplaceAllString(raw, "")))
	if err != nil {
		return nil
	}

	return d.Format(time.RFC3339)
}

// headerForm converts a raw header value to the requested form
func headerForm(form, raw string) (any, bool) {
	switch form {
	case "asRaw":
		return raw, true
	case "asText":
		return asText(raw), true
	case "asAddresses":
		return asAddresses(raw), true
	case "asGroupedAddresses":
		// the groups are not kept, so all of the addresses are in one without a name
		return []object{{"name": nil, "addresses": asAddresses(raw)}}, true
	case "asMessageIds":
		return asBracketed(raw), true
	case "asURLs":
		return asBracketed(raw), true
	case "asDate":
		return asDate(raw), true
	}

	return nil, false
}

// headerProperty returns the value of a "header:{name}[:{form}][:all]" property
func headerProperty(property string, headers []header) (any, error) {
	parts := strings.Split(property, ":")[1:]
	if len(parts) == 0 || parts[0] == "" {
		return nil, invalidArguments("unknown property " + property)
	}
	name, parts := parts[0], parts[1:]

	all := len(parts) > 0 && parts[len(parts)-1] == "all"
	if all {
		parts = parts[:len(parts)-1]
	}

	form := "asRaw"
	if len(parts) == 1 {
		form = parts[0]
	}

	if _, ok := headerForm(form, ""); !ok || len(parts) > 1 {
		return nil, invalidArguments("unknown property " + property)
	}

	values := []any{}
	for _, h := range headers {
		if strings.EqualFold(h.Name, name) {
			v, _ := headerForm(form, h.Value)
			values = append(values, v)
		}
	}

	if all {
		return values, nil
	}
	if len(values) == 0 {
		return nil, nil
	}

	// the last one is used when there is more than one
	return values[len(values)-1], nil
}

// convenienceHeaders are the properties which are short for a header
var convenienceHeaders = map[string]string{
	"messageId":  "header:Message-ID:asMessageIds",
	"inReplyTo":  "header:In-Reply-To:asMessageIds",
	"references": "header:References:asMessageIds",
	"sender":     "header:Sender:asAddresses",
	"from":       "header:From:asAddresses",
	"to":         "header:To:asAddresses",
	"cc":         "header:Cc:asAddresses",
	"bcc":        "header:Bcc:asAddresses",
	"replyTo":    "header:Reply-To:asAddresses",
	"subject":    "header:Subject:asText",
	"sentAt":     "header:Date:asDate",
}
