package jmap

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/ziembor/mailpit/internal/storage"
)

const (
	// limits on the size of a filter, as every part costs time to build and run
	maxFilterConditions = 100
	maxFilterDepth      = 10
	// header conditions are slow, as they are not indexed
	maxHeaderConditions = 10
	// the most IDs a query returns at once
	maxQueryIDs = 1000
)

var sortOptions = []string{"receivedAt", "size", "from", "to", "subject", "hasKeyword"}

type filterOperator struct {
	Operator   string            `json:"operator"`
	Conditions []json.RawMessage `json:"conditions"`
}

type filterCondition struct {
	InMailbox          *string    `json:"inMailbox"`
	InMailboxOtherThan *[]string  `json:"inMailboxOtherThan"`
	Before             *time.Time `json:"before"`
	After              *time.Time `json:"after"`
	MinSize            *uint64    `json:"minSize"`
	MaxSize            *uint64    `json:"maxSize"`
	AllInThread        *string    `json:"allInThreadHaveKeyword"`
	SomeInThread       *string    `json:"someInThreadHaveKeyword"`
	NoneInThread       *string    `json:"noneInThreadHaveKeyword"`
	HasKeyword         *string    `json:"hasKeyword"`
	NotKeyword         *string    `json:"notKeyword"`
	HasAttachment      *bool      `json:"hasAttachment"`
	Text               string     `json:"text"`
	From               string     `json:"from"`
	To                 string     `json:"to"`
	Cc                 string     `json:"cc"`
	Bcc                string     `json:"bcc"`
	Subject            string     `json:"subject"`
	Body               string     `json:"body"`
	Header             *[]string  `json:"header"`
}

func parseFilter(raw json.RawMessage, depth int, count, headers *int) (storage.Filter, error) {
	out := storage.Filter{}

	if *count++; *count > maxFilterConditions || depth > maxFilterDepth {
		return out, fail("unsupportedFilter", "the filter is too complex")
	}

	probe := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return out, invalidArguments("a filter must be an object")
	}

	if _, ok := probe["operator"]; ok {
		op := filterOperator{}
		if err := decodeArgs(raw, &op); err != nil {
			return out, err
		}
		if op.Operator != storage.FilterAnd && op.Operator != storage.FilterOr && op.Operator != storage.FilterNot {
			return out, invalidArguments("unknown filter operator " + op.Operator)
		}

		out.Operator = op.Operator
		for _, c := range op.Conditions {
			f, err := parseFilter(c, depth+1, count, headers)
			if err != nil {
				return out, err
			}
			out.Conditions = append(out.Conditions, f)
		}

		return out, nil
	}

	c := filterCondition{}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return out, fail("unsupportedFilter", err.Error())
	}

	// every property has to match, so each one which cannot be combined with another is a
	// condition of its own
	all := []storage.Filter{{
		Text: c.Text, From: c.From, To: c.To, Cc: c.Cc, Bcc: c.Bcc, Subject: c.Subject, Body: c.Body,
		Before: c.Before, After: c.After, MinSize: c.MinSize, MaxSize: c.MaxSize, HasAttachment: c.HasAttachment,
	}}

	if c.Header != nil {
		if *headers++; *headers > maxHeaderConditions {
			return out, fail("unsupportedFilter", "the filter has too many header conditions")
		}
		f, err := headerFilter(*c.Header)
		if err != nil {
			return out, err
		}
		all = append(all, f)
	}

	if c.InMailbox != nil {
		all = append(all, storage.Filter{Nothing: *c.InMailbox != inboxID})
	}
	if c.InMailboxOtherThan != nil {
		all = append(all, storage.Filter{Nothing: slices.Contains(*c.InMailboxOtherThan, inboxID)})
	}

	// every message is a thread of its own, so the thread conditions are those of the message
	for _, keyword := range []*string{c.HasKeyword, c.AllInThread, c.SomeInThread} {
		if keyword != nil {
			all = append(all, keywordFilter(*keyword))
		}
	}
	for _, keyword := range []*string{c.NotKeyword, c.NoneInThread} {
		if keyword != nil {
			all = append(all, storage.Filter{Operator: storage.FilterNot, Conditions: []storage.Filter{keywordFilter(*keyword)}})
		}
	}

	return storage.Filter{Operator: storage.FilterAnd, Conditions: all}, nil
}

// headerFilter matches the messages which have the header, containing the text if it is given.
// The value is [name] or [name, text].
func headerFilter(value []string) (storage.Filter, error) {
	if len(value) < 1 || len(value) > 2 || value[0] == "" || strings.ContainsFunc(value[0], func(r rune) bool { return r < 33 || r > 126 || r == ':' }) {
		return storage.Filter{}, invalidArguments("header is [name] or [name, text]")
	}

	name, text := value[0], ""
	if len(value) == 2 {
		text = strings.ToLower(value[1])
	}

	return storage.Filter{Match: func(raw []byte) bool {
		return slices.ContainsFunc(parseHeaders(raw), func(h header) bool {
			return strings.EqualFold(h.Name, name) && (text == "" || strings.Contains(strings.ToLower(asText(h.Value)), text))
		})
	}}, nil
}

// keywordFilter matches the messages which have the keyword. $seen is the only one there is.
func keywordFilter(keyword string) storage.Filter {
	if strings.EqualFold(keyword, "$seen") {
		read := true
		return storage.Filter{Read: &read}
	}

	return storage.Filter{Nothing: true}
}

type comparator struct {
	Property    string `json:"property"`
	IsAscending *bool  `json:"isAscending"`
	Collation   string `json:"collation"`
	Keyword     string `json:"keyword"`
}

func parseSort(comparators []comparator) ([]storage.Sort, error) {
	fields := map[string]string{
		"receivedAt": storage.SortReceived,
		"size":       storage.SortSize,
		"from":       storage.SortFrom,
		"to":         storage.SortTo,
		"subject":    storage.SortSubject,
		"hasKeyword": storage.SortRead,
	}

	if len(comparators) > len(fields) {
		return nil, fail("unsupportedSort", "too many sort properties")
	}

	out := []storage.Sort{}
	for _, c := range comparators {
		field, ok := fields[c.Property]
		if !ok || (c.Property == "hasKeyword" && c.Keyword == "") {
			return nil, fail("unsupportedSort", c.Property)
		}
		if c.Collation != "" && c.Collation != "i;ascii-casemap" {
			return nil, fail("unsupportedSort", "unknown collation "+c.Collation)
		}

		// $seen is the only keyword of a captured message, so any other does not change the order
		if c.Property == "hasKeyword" && !strings.EqualFold(c.Keyword, "$seen") {
			continue
		}

		out = append(out, storage.Sort{Field: field, Descending: c.IsAscending != nil && !*c.IsAscending})
	}

	return out, nil
}

// virtualMailbox returns the mailbox if the filter is for one of those in memory. These cannot be
// searched, so it is an error for there to be anything else in the filter.
func virtualMailbox(raw json.RawMessage) (string, error) {
	f := struct {
		Operator   string            `json:"operator"`
		Conditions []json.RawMessage `json:"conditions"`
		InMailbox  string            `json:"inMailbox"`
	}{}
	all := map[string]any{}
	if len(raw) == 0 || json.Unmarshal(raw, &f) != nil || json.Unmarshal(raw, &all) != nil {
		return "", nil
	}

	isVirtual := func(id string) bool { return id == draftsID || id == sentID }

	if isVirtual(f.InMailbox) {
		if len(all) != 1 {
			return "", fail("unsupportedFilter", "Drafts and Sent cannot be searched")
		}

		return f.InMailbox, nil
	}

	if f.Operator != storage.FilterAnd {
		return "", nil
	}
	for _, c := range f.Conditions {
		id, err := virtualMailbox(c)
		if err != nil {
			return "", err
		}
		if id != "" {
			if len(f.Conditions) != 1 {
				return "", fail("unsupportedFilter", "Drafts and Sent cannot be searched")
			}

			return id, nil
		}
	}

	return "", nil
}

// queryMemory returns the IDs of a mailbox in memory, which can only be sorted by receivedAt
func queryMemory(mailbox string, comparators []comparator) ([]string, error) {
	ascending := false
	for _, c := range comparators {
		if c.Property != "receivedAt" {
			return nil, fail("unsupportedSort", c.Property)
		}
		ascending = c.IsAscending == nil || *c.IsAscending
	}

	ids := []string{}
	for _, i := range memory.emails(mailbox) {
		ids = append(ids, i.id)
	}
	if ascending {
		slices.Reverse(ids)
	}

	return ids, nil
}

// unfiltered returns whether a filter matches everything, having no conditions
func unfiltered(raw json.RawMessage) bool {
	conditions := map[string]any{}

	return len(raw) == 0 || (json.Unmarshal(raw, &conditions) == nil && len(conditions) == 0)
}

func emailQuery(args []byte) (any, error) {
	a := struct {
		AccountID       string          `json:"accountId"`
		Filter          json.RawMessage `json:"filter"`
		Sort            []comparator    `json:"sort"`
		Position        int             `json:"position"`
		Anchor          *string         `json:"anchor"`
		AnchorOffset    int             `json:"anchorOffset"`
		Limit           *int            `json:"limit"`
		CalculateTotal  bool            `json:"calculateTotal"`
		CollapseThreads bool            `json:"collapseThreads"` // every thread has one message
	}{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}

	page := pageArgs{a.Position, a.Anchor, a.AnchorOffset, a.Limit, a.CalculateTotal}

	mailbox, err := virtualMailbox(a.Filter)
	if err != nil {
		return nil, err
	}
	if mailbox != "" {
		ids, err := queryMemory(mailbox, a.Sort)
		if err != nil {
			return nil, err
		}

		return paginate(ids, page, maxQueryIDs)
	}

	var filter *storage.Filter
	if len(a.Filter) > 0 && string(a.Filter) != "null" {
		count, headers := 0, 0
		f, err := parseFilter(a.Filter, 1, &count, &headers)
		if err != nil {
			return nil, err
		}
		filter = &f
	}

	order, err := parseSort(a.Sort)
	if err != nil {
		return nil, err
	}

	// with no filter it is every email, so also those which are in memory
	extra := []storage.ExtraMessage{}
	if unfiltered(a.Filter) {
		for _, i := range memory.emails("") {
			extra = append(extra, storage.ExtraMessage{ID: i.id, Received: i.received, Size: len(i.data), Envelope: i.env, Read: i.keywords["$seen"]})
		}
	}

	ids, err := storage.QueryIDs(filter, order, extra...)
	if err != nil {
		return nil, err
	}

	return paginate(ids, page, maxQueryIDs)
}

func threadGet(args []byte) (any, error) {
	a := getArgs{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}
	if a.IDs == nil || len(*a.IDs) > maxObjectsInGet {
		return nil, fail("requestTooLarge", "ask for at most 500 threads, by id")
	}

	res := getResponse{AccountID: accountID, State: state(), List: []object{}, NotFound: []string{}}

	emailIDs := []string{}
	for _, id := range *a.IDs {
		emailIDs = append(emailIDs, strings.TrimPrefix(id, threadPrefix))
	}

	found, err := lookupEmails(emailIDs)
	if err != nil {
		return nil, err
	}

	for _, id := range *a.IDs {
		emailID, ok := strings.CutPrefix(id, threadPrefix)
		if _, exists := found[emailID]; !ok || !exists {
			res.NotFound = append(res.NotFound, id)
			continue
		}

		o, err := selectProperties(object{"id": id, "emailIds": []string{emailID}}, a.Properties)
		if err != nil {
			return nil, err
		}
		res.List = append(res.List, o)
	}

	return res, nil
}
