package jmap

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jhillyerd/enmime/v2"
	"github.com/ziembor/mailpit/config"
	"github.com/ziembor/mailpit/internal/logger"
	"github.com/ziembor/mailpit/internal/mimeparser"
	"github.com/ziembor/mailpit/internal/smtpd"
	"github.com/ziembor/mailpit/internal/storage"
	"github.com/ziembor/mailpit/internal/tools"
)

// setError is why one object of a set was not created, changed or destroyed
type setError struct {
	Type              string   `json:"type"`
	Description       string   `json:"description,omitempty"`
	Properties        []string `json:"properties,omitempty"`
	NotFound          []string `json:"notFound,omitempty"`
	InvalidRecipients []string `json:"invalidRecipients,omitempty"`
	MaxRecipients     int      `json:"maxRecipients,omitempty"`
}

var parser = mimeparser.New()

func snippet(env *enmime.Envelope) string {
	return tools.CreateSnippet(env.Text, env.HTML)
}

// setResponse collects the results of a set
type setResponse struct {
	AccountID    string               `json:"accountId"`
	OldState     string               `json:"oldState"`
	NewState     string               `json:"newState"`
	Created      map[string]object    `json:"created"`
	Updated      map[string]any       `json:"updated"`
	Destroyed    []string             `json:"destroyed"`
	NotCreated   map[string]*setError `json:"notCreated"`
	NotUpdated   map[string]*setError `json:"notUpdated"`
	NotDestroyed map[string]*setError `json:"notDestroyed"`
}

func newSetResponse() *setResponse {
	return &setResponse{
		AccountID: accountID, OldState: state(),
		Created: map[string]object{}, Updated: map[string]any{}, Destroyed: []string{},
		NotCreated: map[string]*setError{}, NotUpdated: map[string]*setError{}, NotDestroyed: map[string]*setError{},
	}
}

// reference returns the ID which "#creationId" refers to
func (c *callContext) reference(id string) string {
	if creationID, ok := strings.CutPrefix(id, "#"); ok {
		if real, ok := c.created[creationID]; ok {
			return real
		}
	}

	return id
}

func checkState(ifInState *string) error {
	if ifInState != nil && *ifInState != state() {
		return fail("stateMismatch", "")
	}

	return nil
}

// mailboxOf returns the only mailbox of a mailboxIds value
func (c *callContext) mailboxOf(ids map[string]bool) (string, bool) {
	if len(ids) != 1 {
		return "", false
	}
	for id, v := range ids {
		id = c.reference(id)

		return id, v && (id == inboxID || id == draftsID || id == sentID)
	}

	return "", false
}

func validKeyword(k string) bool {
	return k != "" && len(k) <= 255 &&
		!strings.ContainsFunc(k, func(r rune) bool { return r <= 0x20 || r >= 0x7f || strings.ContainsRune(`(){]%*"\`, r) })
}

func normaliseKeywords(in map[string]bool) (map[string]bool, bool) {
	out := map[string]bool{}
	for k, v := range in {
		if !v || !validKeyword(k) {
			return nil, false
		}
		out[strings.ToLower(k)] = true
	}

	return out, true
}

// save adds a message to a mailbox. Those of the inbox are captured, as if they had been received
// but without being relayed or forwarded, and the others are kept in memory.
func (c *callContext) save(data []byte, mailbox string, keywords map[string]bool, received time.Time) (object, *setError) {
	if len(data) > UploadLimit() {
		return nil, &setError{Type: "tooLarge"}
	}

	env, err := parser.ReadEnvelope(bytes.NewReader(data))
	if err != nil {
		return nil, &setError{Type: "invalidEmail", Description: "the message cannot be parsed"}
	}

	var id string

	if mailbox == inboxID {
		if config.DemoMode {
			return nil, &setError{Type: "forbidden", Description: "disabled for demonstration purposes"}
		}
		for k := range keywords {
			if k != "$seen" {
				return nil, invalidProperties("keywords")
			}
		}

		stored := slices.Clone(data)
		if id, err = smtpd.StoreWithinBudget(&stored, &c.user, received); err != nil {
			logger.Log().Warnf("[jmap] %s", err.Error())
			return nil, &setError{Type: "serverFail", Description: "the message could not be stored"}
		}
		if keywords["$seen"] {
			if err := storage.MarkRead([]string{id}); err != nil {
				logger.Log().Warnf("[jmap] %s", err.Error())
			}
		}
	} else {
		if received.IsZero() {
			received = time.Now()
		}
		id = memory.add(draftPrefix, item{mailbox: mailbox, keywords: keywords, data: data, env: env, received: received}).id
	}

	return object{"id": id, "blobId": id, "threadId": threadPrefix + id, "size": len(data)}, nil
}

func (c *callContext) createEmail(properties map[string]json.RawMessage) (object, *setError) {
	mailboxIDs := map[string]bool{}
	keywords := map[string]bool{}
	received := time.Time{}

	for name, target := range map[string]any{"mailboxIds": &mailboxIDs, "keywords": &keywords, "receivedAt": &received} {
		if raw, ok := properties[name]; ok {
			if err := json.Unmarshal(raw, target); err != nil {
				return nil, invalidProperties(name)
			}
		}
	}

	mailbox, ok := c.mailboxOf(mailboxIDs)
	if !ok {
		return nil, invalidProperties("mailboxIds")
	}
	keywords, ok = normaliseKeywords(keywords)
	if !ok {
		return nil, invalidProperties("keywords")
	}

	data, serr := compose(properties)
	if serr != nil {
		return nil, serr
	}

	return c.save(data, mailbox, keywords, received)
}

// patched returns what a patch changes the mailbox and keywords of an email to
func (c *callContext) patched(e *email, patch map[string]json.RawMessage) (string, map[string]bool, *setError) {
	mailboxIDs := map[string]bool{e.mailbox: true}
	keywords := maps.Clone(e.keywords)
	if keywords == nil {
		keywords = map[string]bool{}
	}

	targets := map[string]*map[string]bool{"mailboxIds": &mailboxIDs, "keywords": &keywords}

	// a whole value is set before any part of it
	for name, target := range targets {
		if raw, ok := patch[name]; ok {
			value := map[string]bool{}
			if err := json.Unmarshal(raw, &value); err != nil {
				return "", nil, invalidProperties(name)
			}
			*target = value
		}
	}

	for path, raw := range patch {
		if path == "mailboxIds" || path == "keywords" {
			continue
		}

		name, key, ok := strings.Cut(path, "/")
		target, known := targets[name]
		if !known || !ok {
			return "", nil, invalidProperties(path)
		}
		if _, both := patch[name]; both {
			return "", nil, &setError{Type: "invalidPatch"}
		}
		key = strings.ReplaceAll(strings.ReplaceAll(key, "~1", "/"), "~0", "~")
		if name == "keywords" {
			key = strings.ToLower(key)
		} else {
			key = c.reference(key)
		}

		switch string(raw) {
		case "true":
			(*target)[key] = true
		case "null":
			delete(*target, key)
		default:
			return "", nil, invalidProperties(path)
		}
	}

	mailbox, ok := c.mailboxOf(mailboxIDs)
	// a message cannot become captured or stop being so
	if !ok || e.captured != (mailbox == inboxID) {
		return "", nil, invalidProperties("mailboxIds")
	}

	keywords, ok = normaliseKeywords(keywords)
	if !ok {
		return "", nil, invalidProperties("keywords")
	}
	if e.captured {
		for k := range keywords {
			if k != "$seen" {
				return "", nil, invalidProperties("keywords")
			}
		}
	}

	return mailbox, keywords, nil
}

func (c *callContext) updateEmail(id string, patch map[string]json.RawMessage) *setError {
	found, err := lookupEmails([]string{id})
	if err != nil {
		logger.Log().Errorf("[jmap] %s", err.Error())
		return &setError{Type: "serverFail"}
	}
	e, ok := found[id]
	if !ok {
		return &setError{Type: "notFound"}
	}

	mailbox, keywords, serr := c.patched(e, patch)
	if serr != nil {
		return serr
	}

	if !e.captured {
		if !memory.update(id, mailbox, keywords) {
			return &setError{Type: "notFound"}
		}

		return nil
	}

	if keywords["$seen"] {
		err = storage.MarkRead([]string{id})
	} else {
		err = storage.MarkUnread([]string{id})
	}
	if err != nil {
		logger.Log().Errorf("[jmap] %s", err.Error())
		return &setError{Type: "serverFail"}
	}

	return nil
}

func (c *callContext) destroyEmails(ids []string, res *setResponse) error {
	captured := []string{}

	for _, id := range ids {
		id = c.reference(id)
		found, err := lookupEmails([]string{id})
		if err != nil {
			return err
		}
		e, ok := found[id]
		switch {
		case !ok || slices.Contains(res.Destroyed, id):
			res.NotDestroyed[id] = &setError{Type: "notFound"}
			continue
		case e.captured:
			captured = append(captured, id)
		default:
			memory.remove(id)
		}
		res.Destroyed = append(res.Destroyed, id)
	}

	return storage.DeleteMessages(captured)
}

type emailSetArgs struct {
	AccountID string                                `json:"accountId"`
	IfInState *string                               `json:"ifInState"`
	Create    map[string]map[string]json.RawMessage `json:"create"`
	Update    map[string]map[string]json.RawMessage `json:"update"`
	Destroy   []string                              `json:"destroy"`
}

func emailSet(c *callContext, args []byte) (any, error) {
	a := emailSetArgs{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}

	return c.setEmails(a)
}

func (c *callContext) setEmails(a emailSetArgs) (*setResponse, error) {
	if len(a.Create)+len(a.Update)+len(a.Destroy) > maxObjectsInSet {
		return nil, fail("requestTooLarge", "too many objects")
	}
	if err := checkState(a.IfInState); err != nil {
		return nil, err
	}

	res := newSetResponse()

	for _, creationID := range slices.Sorted(maps.Keys(a.Create)) {
		created, serr := c.createEmail(a.Create[creationID])
		if serr != nil {
			res.NotCreated[creationID] = serr
			continue
		}
		res.Created[creationID] = created
		c.created[creationID] = created["id"].(string)
	}

	for _, key := range slices.Sorted(maps.Keys(a.Update)) {
		id := c.reference(key)
		if serr := c.updateEmail(id, a.Update[key]); serr != nil {
			res.NotUpdated[id] = serr
			continue
		}
		res.Updated[id] = nil
	}

	if err := c.destroyEmails(a.Destroy, res); err != nil {
		return nil, err
	}

	res.NewState = state()

	return res, nil
}

func emailImport(c *callContext, args []byte) (any, error) {
	a := struct {
		AccountID string  `json:"accountId"`
		IfInState *string `json:"ifInState"`
		Emails    map[string]struct {
			BlobID     string          `json:"blobId"`
			MailboxIDs map[string]bool `json:"mailboxIds"`
			Keywords   map[string]bool `json:"keywords"`
			ReceivedAt time.Time       `json:"receivedAt"`
		} `json:"emails"`
	}{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}
	if a.Emails == nil {
		return nil, invalidArguments("emails is required")
	}
	if len(a.Emails) > maxObjectsInSet {
		return nil, fail("requestTooLarge", "too many emails")
	}
	if err := checkState(a.IfInState); err != nil {
		return nil, err
	}

	res := newSetResponse()

	for _, creationID := range slices.Sorted(maps.Keys(a.Emails)) {
		e := a.Emails[creationID]

		mailbox, ok := c.mailboxOf(e.MailboxIDs)
		if !ok {
			res.NotCreated[creationID] = invalidProperties("mailboxIds")
			continue
		}
		keywords, ok := normaliseKeywords(e.Keywords)
		if !ok {
			res.NotCreated[creationID] = invalidProperties("keywords")
			continue
		}
		data, ok := blob(c.reference(e.BlobID))
		if !ok {
			// RFC 8621 section 4.8 has this rather than blobNotFound
			res.NotCreated[creationID] = invalidProperties("blobId")
			continue
		}
		// a message has a header
		if headers := parseHeaders(data); len(headers) == 0 {
			res.NotCreated[creationID] = &setError{Type: "invalidEmail"}
			continue
		}

		created, serr := c.save(data, mailbox, keywords, e.ReceivedAt)
		if serr != nil {
			res.NotCreated[creationID] = serr
			continue
		}
		res.Created[creationID] = created
		c.created[creationID] = created["id"].(string)
	}

	res.NewState = state()

	return object{
		"accountId":  accountID,
		"oldState":   res.OldState,
		"newState":   res.NewState,
		"created":    res.Created,
		"notCreated": res.NotCreated,
	}, nil
}
