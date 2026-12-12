// Package jmap is a JMAP server (RFC 8620 and RFC 8621) to read and submit messages.
//
// Mailpit has a single mailbox, so there is one account which every JMAP user shares, with one
// mailbox of captured messages (Inbox), and every message is a thread of its own. Drafts and Sent
// only exist in memory.
package jmap

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/ziembor/mailpit/config"
	"github.com/ziembor/mailpit/internal/logger"
)

const (
	capabilityCore = "urn:ietf:params:jmap:core"
	capabilityMail = "urn:ietf:params:jmap:mail"
	capabilitySend = "urn:ietf:params:jmap:submission"

	accountID = "mailpit"
	inboxID   = "inbox"

	// MaxRequestSize is the largest API request
	MaxRequestSize = 5 << 20

	maxConcurrentRequests = 4
	maxCallsInRequest     = 16
	maxObjectsInGet       = 500
	maxObjectsInSet       = 500
)

var (
	// maxResolvedBytes is how much the result references of a request can add to it. Without
	// this, calls which each refer to the results of the previous one grow exponentially.
	maxResolvedBytes = 16 << 20

	// maxResponseBytes is the most all of the responses to a request can be together
	maxResponseBytes = 50 << 20

	// running limits the number of API requests which are handled at the same time
	running = make(chan struct{}, maxConcurrentRequests)
)

// methodError is the error of a single method call
type methodError struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

func (e *methodError) Error() string {
	return e.Type + ": " + e.Description
}

func fail(errorType, description string) *methodError {
	return &methodError{Type: errorType, Description: description}
}

func invalidArguments(description string) *methodError {
	return fail("invalidArguments", description)
}

// callContext is what the method calls of a request share
type callContext struct {
	user       string
	remoteAddr string
	created    map[string]string // IDs by creation ID
	also       []namedResult     // further responses of the current call
}

type namedResult struct {
	name  string
	value any
}

type method struct {
	capability string
	call       func(c *callContext, args []byte) (any, error)
}

// simple is a method which does not use the context
func simple(fn func([]byte) (any, error)) func(*callContext, []byte) (any, error) {
	return func(_ *callContext, args []byte) (any, error) { return fn(args) }
}

var methods map[string]method

func init() {
	methods = map[string]method{
		"Core/echo":               {capabilityCore, simple(coreEcho)},
		"Mailbox/get":             {capabilityMail, simple(mailboxGet)},
		"Mailbox/query":           {capabilityMail, simple(mailboxQuery)},
		"Mailbox/changes":         {capabilityMail, simple(changes(typeMailbox))},
		"Thread/get":              {capabilityMail, simple(threadGet)},
		"Thread/changes":          {capabilityMail, simple(changes(typeThread))},
		"Email/get":               {capabilityMail, simple(emailGet)},
		"Email/query":             {capabilityMail, simple(emailQuery)},
		"Email/set":               {capabilityMail, emailSet},
		"Email/import":            {capabilityMail, emailImport},
		"Email/changes":           {capabilityMail, simple(changes(typeEmail))},
		"Email/queryChanges":      {capabilityMail, simple(queryChanges)},
		"Identity/get":            {capabilitySend, identityGet},
		"Identity/changes":        {capabilitySend, simple(changes(typeIdentity))},
		"EmailSubmission/get":     {capabilitySend, submissionGet},
		"EmailSubmission/set":     {capabilitySend, submissionSet},
		"EmailSubmission/changes": {capabilitySend, simple(changes(typeSubmission))},
	}
}

type invocation struct {
	name   string
	args   map[string]json.RawMessage
	callID string
}

func (i *invocation) UnmarshalJSON(b []byte) error {
	parts := []json.RawMessage{}
	if err := json.Unmarshal(b, &parts); err != nil {
		return err
	}
	if len(parts) != 3 {
		return errors.New("a method call is [name, arguments, call id]")
	}
	if err := json.Unmarshal(parts[0], &i.name); err != nil {
		return err
	}
	if err := json.Unmarshal(parts[1], &i.args); err != nil {
		return err
	}
	if i.args == nil {
		return errors.New("method arguments must be an object")
	}

	return json.Unmarshal(parts[2], &i.callID)
}

type request struct {
	Using       []string          `json:"using"`
	MethodCalls []invocation      `json:"methodCalls"`
	CreatedIDs  map[string]string `json:"createdIds"`
}

type response struct {
	MethodResponses []any             `json:"methodResponses"`
	CreatedIDs      map[string]string `json:"createdIds,omitempty"`
	SessionState    string            `json:"sessionState"`
}

// APIHandler handles JMAP API requests
func APIHandler(w http.ResponseWriter, r *http.Request) {
	// requiring this type means a page on another site cannot send a request without a CORS
	// preflight, which is refused unless its origin is allowed
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		problem(w, http.StatusBadRequest, "notJSON", "the content type must be application/json", "")
		return
	}

	select {
	case running <- struct{}{}:
		defer func() { <-running }()
	default:
		problem(w, http.StatusTooManyRequests, "limit", "too many requests at once", "maxConcurrentRequests")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestSize))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			problem(w, http.StatusBadRequest, "limit", "the request is too large", "maxSizeRequest")
			return
		}
		problem(w, http.StatusBadRequest, "notJSON", "the request could not be read", "")
		return
	}

	if !json.Valid(body) {
		problem(w, http.StatusBadRequest, "notJSON", "the request is not valid JSON", "")
		return
	}

	req := request{}
	if err := json.Unmarshal(body, &req); err != nil || req.Using == nil || req.MethodCalls == nil {
		problem(w, http.StatusBadRequest, "notRequest", "the request is not a JMAP request", "")
		return
	}

	using := map[string]bool{}
	for _, c := range req.Using {
		if c != capabilityCore && c != capabilityMail && c != capabilitySend {
			problem(w, http.StatusBadRequest, "unknownCapability", "unknown capability "+c, "")
			return
		}
		using[c] = true
	}

	if len(req.MethodCalls) > maxCallsInRequest {
		problem(w, http.StatusBadRequest, "limit", "too many method calls", "maxCallsInRequest")
		return
	}

	user, _, _ := r.BasicAuth()

	c := &callContext{user: user, remoteAddr: r.RemoteAddr, created: map[string]string{}}
	maps.Copy(c.created, req.CreatedIDs)

	res := response{MethodResponses: process(c, req, using), SessionState: sessionState(user)}
	// only a client which gives these wants them back
	if req.CreatedIDs != nil {
		res.CreatedIDs = c.created
	}

	writeJSON(w, http.StatusOK, res)
}

type result struct {
	name string
	body []byte
}

// process runs the method calls in order
func process(c *callContext, req request, using map[string]bool) []any {
	responses := []any{}
	results := map[string][]result{} // by call ID
	resolved, total := 0, 0

	for _, call := range req.MethodCalls {
		c.also = nil

		value, err := run(c, call, using, results, &resolved)
		for _, r := range append([]namedResult{{call.name, value}}, c.also...) {
			var body []byte
			if err == nil {
				body, err = json.Marshal(r.value)
			}
			if err == nil && total+len(body) > maxResponseBytes {
				err = fail("requestTooLarge", "the responses are too large, ask for less at once")
			}

			if err != nil {
				merr := &methodError{}
				if !errors.As(err, &merr) {
					logger.Log().Errorf("[jmap] %s: %s", call.name, err.Error())
					merr = fail("serverFail", "the method failed")
				}
				responses = append(responses, []any{"error", merr, call.callID})
				break
			}

			total += len(body)
			results[call.callID] = append(results[call.callID], result{r.name, body})
			responses = append(responses, []any{r.name, json.RawMessage(body), call.callID})
		}
	}

	return responses
}

func run(c *callContext, call invocation, using map[string]bool, results map[string][]result, resolved *int) (any, error) {
	m, ok := methods[call.name]
	if !ok || !using[m.capability] {
		return nil, fail("unknownMethod", "")
	}

	if err := resolveReferences(call.args, results, resolved); err != nil {
		return nil, err
	}

	args, err := json.Marshal(call.args)
	if err != nil {
		return nil, err
	}

	return m.call(c, args)
}

// resolveReferences replaces the "#name" arguments with the values they refer to (RFC 8620 section 3.7)
func resolveReferences(args map[string]json.RawMessage, results map[string][]result, resolved *int) error {
	for key, raw := range args {
		name, isRef := strings.CutPrefix(key, "#")
		if !isRef {
			continue
		}

		if _, ok := args[name]; ok {
			return invalidArguments(name + " is given both as a value and as a reference")
		}

		ref := struct {
			ResultOf string `json:"resultOf"`
			Name     string `json:"name"`
			Path     string `json:"path"`
		}{}
		if err := json.Unmarshal(raw, &ref); err != nil {
			return fail("invalidResultReference", "malformed reference")
		}

		value, ok := resolve(results[ref.ResultOf], ref.Name, ref.Path)
		if !ok {
			return fail("invalidResultReference", "nothing matches "+key)
		}

		b, err := json.Marshal(value)
		if err != nil {
			return err
		}

		if *resolved += len(b); *resolved > maxResolvedBytes {
			return fail("requestTooLarge", "the result references are too large")
		}

		delete(args, key)
		args[name] = b
	}

	return nil
}

func resolve(results []result, name, path string) (any, bool) {
	for _, r := range results {
		if r.name != name {
			continue
		}

		var v any
		d := json.NewDecoder(bytes.NewReader(r.body))
		d.UseNumber()
		if err := d.Decode(&v); err != nil {
			return nil, false
		}

		return pointer(v, path)
	}

	return nil, false
}

// pointer evaluates a JSON pointer, where "*" applies the rest of the path to every item of an array
func pointer(v any, path string) (any, bool) {
	if path == "" {
		return v, true
	}

	rest, ok := strings.CutPrefix(path, "/")
	if !ok {
		return nil, false
	}

	token, rest, more := strings.Cut(rest, "/")
	if more {
		rest = "/" + rest
	}

	switch t := v.(type) {
	case map[string]any:
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		next, ok := t[token]
		if !ok {
			return nil, false
		}

		return pointer(next, rest)
	case []any:
		if token == "*" {
			out := []any{}
			for _, item := range t {
				next, ok := pointer(item, rest)
				if !ok {
					return nil, false
				}
				if list, isList := next.([]any); isList {
					out = append(out, list...)
				} else {
					out = append(out, next)
				}
			}

			return out, true
		}

		i, err := strconv.Atoi(token)
		if err != nil || i < 0 || i >= len(t) {
			return nil, false
		}

		return pointer(t[i], rest)
	}

	return nil, false
}

// decodeArgs decodes the arguments of a method, refusing any it does not have
func decodeArgs(args []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return invalidArguments(err.Error())
	}

	return nil
}

func checkAccount(id string) error {
	if id == "" {
		return invalidArguments("accountId is required")
	}
	if id != accountID {
		return fail("accountNotFound", "")
	}

	return nil
}

func coreEcho(args []byte) (any, error) {
	return json.RawMessage(args), nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logger.Log().Debugf("[jmap] %s", err.Error())
	}
}

// problem writes a request-level error (RFC 7807)
func problem(w http.ResponseWriter, status int, errorType, detail, limit string) {
	p := map[string]any{
		"type":   "urn:ietf:params:jmap:error:" + errorType,
		"status": status,
		"detail": detail,
	}
	if limit != "" {
		p["limit"] = limit
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

func sessionState(user string) string {
	h := sha256.Sum256([]byte(config.Version + "\x00" + config.Webroot + "\x00" + user))

	return hex.EncodeToString(h[:8])
}

// SessionHandler returns the JMAP session resource
func SessionHandler(w http.ResponseWriter, r *http.Request) {
	user, _, _ := r.BasicAuth()

	// the request has passed the Host check, so this is a name the server is reached by
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	base := scheme + "://" + r.Host + config.Webroot + "jmap/"

	writeJSON(w, http.StatusOK, map[string]any{
		"capabilities": map[string]any{
			capabilityCore: map[string]any{
				"maxSizeUpload":         UploadLimit(),
				"maxConcurrentUpload":   1,
				"maxSizeRequest":        MaxRequestSize,
				"maxConcurrentRequests": maxConcurrentRequests,
				"maxCallsInRequest":     maxCallsInRequest,
				"maxObjectsInGet":       maxObjectsInGet,
				"maxObjectsInSet":       maxObjectsInSet,
				"collationAlgorithms":   []string{"i;ascii-casemap"},
			},
			capabilityMail: map[string]any{},
			capabilitySend: map[string]any{},
		},
		"accounts": map[string]any{
			accountID: map[string]any{
				"name":       user,
				"isPersonal": true,
				"isReadOnly": false,
				"accountCapabilities": map[string]any{
					capabilityCore: map[string]any{},
					capabilityMail: map[string]any{
						"maxMailboxesPerEmail":       1,
						"maxMailboxDepth":            1,
						"maxSizeMailboxName":         100,
						"maxSizeAttachmentsPerEmail": config.MaxMessageSize << 20,
						"emailQuerySortOptions":      sortOptions,
						"mayCreateTopLevelMailbox":   false,
					},
					capabilitySend: map[string]any{"maxDelayedSend": 0, "submissionExtensions": map[string]any{}},
				},
			},
		},
		"primaryAccounts": map[string]any{capabilityCore: accountID, capabilityMail: accountID, capabilitySend: accountID},
		"username":        user,
		"apiUrl":          base + "api",
		"downloadUrl":     base + "download/{accountId}/{blobId}/{name}?type={type}",
		"uploadUrl":       base + "upload/{accountId}",
		"eventSourceUrl":  base + "eventsource?types={types}&closeafter={closeafter}&ping={ping}",
		"state":           sessionState(user),
	})
}
