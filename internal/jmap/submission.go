package jmap

import (
	"bytes"
	"encoding/json"
	"maps"
	"net"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ziembor/mailpit/config"
	"github.com/ziembor/mailpit/internal/logger"
	"github.com/ziembor/mailpit/internal/shortuuid"
	"github.com/ziembor/mailpit/internal/smtpd"
	"github.com/ziembor/mailpit/internal/storage"
	"github.com/ziembor/mailpit/internal/tools"
)

const (
	identityID = "default"
	// how many submissions are remembered
	maxSubmissions = 100
)

var submissions struct {
	sync.Mutex
	list []object // oldest first
}

// identity is the only one. Mail can be sent from any address, not only this.
func identity(user string) object {
	address := user
	if !validAddress(address) || !strings.Contains(address, "@") {
		address = "mailpit@localhost"
		if local := user + "@localhost"; validAddress(local) {
			address = local
		}
	}

	return object{
		"id":            identityID,
		"name":          user,
		"email":         address,
		"replyTo":       nil,
		"bcc":           nil,
		"textSignature": "",
		"htmlSignature": "",
		"mayDelete":     false,
	}
}

// getObjects is the response of a Foo/get of objects which are in memory
func getObjects(args []byte, all []object) (any, error) {
	a := getArgs{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}

	byID := map[string]object{}
	ids := []string{}
	for _, o := range all {
		id := o["id"].(string)
		byID[id] = o
		ids = append(ids, id)
	}
	if a.IDs != nil {
		ids = *a.IDs
	}
	if len(ids) > maxObjectsInGet {
		return nil, fail("requestTooLarge", "too many ids")
	}

	res := getResponse{AccountID: accountID, State: state(), List: []object{}, NotFound: []string{}}
	for _, id := range ids {
		o, ok := byID[id]
		if !ok {
			res.NotFound = append(res.NotFound, id)
			continue
		}
		o, err := selectProperties(o, a.Properties)
		if err != nil {
			return nil, err
		}
		res.List = append(res.List, o)
	}

	return res, nil
}

func identityGet(c *callContext, args []byte) (any, error) {
	return getObjects(args, []object{identity(c.user)})
}

func submissionGet(_ *callContext, args []byte) (any, error) {
	submissions.Lock()
	list := slices.Clone(submissions.list)
	submissions.Unlock()

	return getObjects(args, list)
}

type envelopeAddress struct {
	Email      string         `json:"email"`
	Parameters map[string]any `json:"parameters"` // ignored
}

type submissionCreate struct {
	IdentityID string `json:"identityId"`
	EmailID    string `json:"emailId"`
	Envelope   *struct {
		MailFrom envelopeAddress   `json:"mailFrom"`
		RcptTo   []envelopeAddress `json:"rcptTo"`
	} `json:"envelope"`
}

// removeHeader returns the message without any header of the name
func removeHeader(data []byte, name string) []byte {
	out := make([]byte, 0, len(data))
	skipping := false

	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n') + 1
		if end == 0 {
			end = len(data)
		}
		line := data[:end]

		if len(bytes.TrimRight(line, "\r\n")) == 0 {
			break // the rest is the body
		}
		data = data[end:]

		if line[0] != ' ' && line[0] != '\t' {
			key, _, _ := strings.Cut(string(line), ":")
			skipping = strings.EqualFold(strings.TrimSpace(key), name)
		}
		if !skipping {
			out = append(out, line...)
		}
	}

	return append(out, data...)
}

// envelopeOf returns the sender and recipients which the headers of a message give
func envelopeOf(headers []header) (from string, to []string) {
	addresses := func(name string) []string {
		out := []string{}
		for _, h := range headers {
			if strings.EqualFold(h.Name, name) {
				for _, a := range asAddresses(h.Value) {
					out = append(out, tools.EnvelopeAddress(&mail.Address{Address: a.Email}))
				}
			}
		}

		return out
	}

	if senders := append(addresses("Sender"), addresses("From")...); len(senders) > 0 {
		from = senders[0]
	}
	for _, name := range []string{"To", "Cc", "Bcc"} {
		to = append(to, addresses(name)...)
	}

	return from, to
}

// send captures the email as the SMTP server does one which it receives, so it is also relayed or
// forwarded if that is configured
func (c *callContext) send(s submissionCreate) (object, *setError) {
	if config.DemoMode {
		return nil, &setError{Type: "forbiddenToSend", Description: "disabled for demonstration purposes"}
	}
	if s.IdentityID != identityID {
		return nil, invalidProperties("identityId")
	}

	emailID := c.reference(s.EmailID)
	found, err := lookupEmails([]string{emailID})
	if err != nil {
		logger.Log().Errorf("[jmap] %s", err.Error())
		return nil, &setError{Type: "serverFail"}
	}
	e, ok := found[emailID]
	if !ok {
		return nil, invalidProperties("emailId")
	}
	data, err := e.raw()
	if err != nil {
		return nil, invalidProperties("emailId")
	}
	if len(data) > UploadLimit() {
		return nil, &setError{Type: "tooLarge"}
	}

	from, to := envelopeOf(parseHeaders(data))
	if s.Envelope != nil {
		from, to = s.Envelope.MailFrom.Email, []string{}
		for _, r := range s.Envelope.RcptTo {
			to = append(to, r.Email)
		}
	}

	if !validAddress(from) {
		return nil, &setError{Type: "forbiddenMailFrom", Description: "there is no valid sender address"}
	}

	recipients, invalid := []string{}, []string{}
	for _, r := range to {
		switch {
		case !validAddress(r):
			invalid = append(invalid, r)
		case config.SMTPAllowedRecipientsRegexp != nil && !config.SMTPAllowedRecipientsRegexp.MatchString(r):
			if !config.SMTPIgnoreRejectedRecipients {
				invalid = append(invalid, r)
			}
		case !slices.Contains(recipients, r):
			recipients = append(recipients, r)
		}
	}
	limit := config.SMTPMaxRecipients
	if limit == 0 {
		limit = 100
	}
	switch {
	case len(to) == 0:
		return nil, &setError{Type: "noRecipients"}
	case len(invalid) > 0:
		return nil, &setError{Type: "invalidRecipients", InvalidRecipients: invalid}
	case len(recipients) > limit:
		return nil, &setError{Type: "tooManyRecipients", MaxRecipients: limit}
	}

	// if every recipient is to be ignored, it is accepted and goes nowhere
	if len(recipients) > 0 {
		// a recipient who is only in the Bcc must not be seen by the others. It is added to the
		// captured message again, after any relaying, as it is not in the headers.
		message := removeHeader(data, "Bcc")

		origin := &net.IPAddr{IP: net.IPv4(127, 0, 0, 1)}
		if host, _, err := net.SplitHostPort(c.remoteAddr); err == nil {
			origin.IP = net.ParseIP(host)
		}

		if _, err := smtpd.SaveToDatabase(origin, from, recipients, message, &c.user); err != nil {
			logger.Log().Warnf("[jmap] submission: %s", err.Error())
			return nil, &setError{Type: "forbiddenToSend", Description: err.Error()}
		}
	}

	submission := object{
		"id":             shortuuid.New(),
		"identityId":     identityID,
		"emailId":        emailID,
		"threadId":       threadPrefix + emailID,
		"envelope":       s.Envelope,
		"sendAt":         time.Now().UTC().Format(time.RFC3339),
		"undoStatus":     "final",
		"deliveryStatus": nil,
		"dsnBlobIds":     []string{},
		"mdnBlobIds":     []string{},
	}

	submissions.Lock()
	submissions.list = append(submissions.list, submission)
	dropped := ""
	if len(submissions.list) > maxSubmissions {
		dropped, _ = submissions.list[0]["id"].(string)
		submissions.list = submissions.list[1:]
	}
	submissions.Unlock()

	memory.Lock()
	memory.record(memoryChange{id: submission["id"].(string), kind: storage.MessageAdded, submission: true})
	if dropped != "" {
		memory.record(memoryChange{id: dropped, kind: storage.MessageDeleted, submission: true})
	}
	memory.Unlock()

	return submission, nil
}

func submissionSet(c *callContext, args []byte) (any, error) {
	a := struct {
		AccountID             string                                `json:"accountId"`
		IfInState             *string                               `json:"ifInState"`
		Create                map[string]json.RawMessage            `json:"create"`
		Update                map[string]json.RawMessage            `json:"update"`
		Destroy               []string                              `json:"destroy"`
		OnSuccessUpdateEmail  map[string]map[string]json.RawMessage `json:"onSuccessUpdateEmail"`
		OnSuccessDestroyEmail []string                              `json:"onSuccessDestroyEmail"`
	}{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}
	if len(a.Create)+len(a.Update)+len(a.Destroy) > maxObjectsInSet {
		return nil, fail("requestTooLarge", "too many objects")
	}
	if err := checkState(a.IfInState); err != nil {
		return nil, err
	}

	res := newSetResponse()
	then := emailSetArgs{AccountID: accountID, Update: map[string]map[string]json.RawMessage{}}

	for _, creationID := range slices.Sorted(maps.Keys(a.Create)) {
		s := submissionCreate{}
		d := json.NewDecoder(bytes.NewReader(a.Create[creationID]))
		d.DisallowUnknownFields()
		if err := d.Decode(&s); err != nil {
			res.NotCreated[creationID] = &setError{Type: "invalidProperties", Description: err.Error()}
			continue
		}

		submission, serr := c.send(s)
		if serr != nil {
			res.NotCreated[creationID] = serr
			continue
		}
		id, emailID := submission["id"].(string), submission["emailId"].(string)
		res.Created[creationID] = object{
			"id": id, "threadId": submission["threadId"], "sendAt": submission["sendAt"], "undoStatus": "final",
		}
		c.created[creationID] = id

		for _, key := range []string{"#" + creationID, id} {
			if patch, ok := a.OnSuccessUpdateEmail[key]; ok {
				then.Update[emailID] = patch
			}
			if slices.Contains(a.OnSuccessDestroyEmail, key) {
				then.Destroy = append(then.Destroy, emailID)
			}
		}
	}

	// a submission cannot be changed, and has been sent already
	for id := range a.Update {
		res.NotUpdated[id] = &setError{Type: "cannotUnsend"}
	}
	for _, id := range a.Destroy {
		res.NotDestroyed[id] = &setError{Type: "forbidden"}
	}

	if len(then.Update) > 0 || len(then.Destroy) > 0 {
		emails, err := c.setEmails(then)
		if err != nil {
			return nil, err
		}
		c.also = append(c.also, namedResult{"Email/set", emails})
	}

	res.NewState = state()

	return res, nil
}
