package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jhillyerd/enmime/v2"
	"github.com/ziembor/mailpit/internal/logger"
)

// Filter operators
const (
	FilterAnd = "AND"
	FilterOr  = "OR"
	FilterNot = "NOT"
)

// Filter is a structured message filter. It is either an operator applied to other filters, or a
// condition, where every field which is set has to match.
type Filter struct {
	// Operator is FilterAnd, FilterOr or FilterNot, or blank for a condition
	Operator   string
	Conditions []Filter

	// Nothing matches no messages
	Nothing bool

	Text    string // headers, body and attachment names
	Body    string // as Text, as the body is not indexed separately
	From    string
	To      string
	Cc      string
	Bcc     string
	Subject string

	Before  *time.Time // received before
	After   *time.Time // received at or after
	MinSize *uint64    // size is at least
	MaxSize *uint64    // size is less than

	HasAttachment *bool
	Read          *bool

	// Match is called with the raw message, for what is not indexed. As every message is read
	// to do this, it is much slower than the other conditions.
	Match func(raw []byte) bool

	// the IDs of the messages which Match matched
	matched []string
}

// Sort fields for QueryIDs
const (
	SortReceived = "received"
	SortSize     = "size"
	SortFrom     = "from"
	SortTo       = "to"
	SortSubject  = "subject"
	SortRead     = "read"
)

// Sort is one level of a sort order
type Sort struct {
	Field      string
	Descending bool
}

// GetEnvelope returns the parsed envelope and raw size of a message without marking it as read.
// The envelope is shared and must not be modified.
func GetEnvelope(id string) (*enmime.Envelope, uint64, error) {
	dbLastAction.touch()

	return getCachedEnvelope(id)
}

// ExtraMessage is a message which is not in the database, to be ordered among those which are
type ExtraMessage struct {
	ID       string
	Received time.Time
	Size     int
	Envelope *enmime.Envelope
	Read     bool
}

// extraSource returns the table of messages with the extra ones added to it, and its argument
func extraSource(extra []ExtraMessage) (string, any, error) {
	type row struct {
		ID, Subject, MetaSearchText string
		Metadata                    string
		Created                     int64
		Size, Read                  int
	}

	rows := make([]row, 0, len(extra))
	for _, m := range extra {
		// these are made as for a stored message, so that they sort the same way
		meta := Metadata{To: addressToSlice(m.Envelope, "To")}
		if from := addressToSlice(m.Envelope, "From"); len(from) > 0 {
			meta.From = from[0]
		}
		subject := m.Envelope.GetHeader("Subject")
		search, err := createMetaSearchText(meta, subject)
		if err != nil {
			return "", nil, err
		}
		read := 0
		if m.Read {
			read = 1
		}
		b, err := json.Marshal(meta)
		if err != nil {
			return "", nil, err
		}
		rows = append(rows, row{ID: m.ID, Subject: subject, MetaSearchText: search, Metadata: string(b), Created: m.Received.UnixMilli(), Size: m.Size, Read: read})
	}

	b, err := json.Marshal(rows)
	if err != nil {
		return "", nil, err
	}

	columns := []string{}
	for _, c := range []string{"ID", "Created", "Size", "Subject", "Metadata", "MetaSearchText", "Read"} {
		columns = append(columns, "json_extract(value, '$."+c+"')")
	}

	source := fmt.Sprintf(`(SELECT ID, Created, Size, Subject, Metadata, MetaSearchText, Read FROM %s UNION ALL SELECT %s FROM json_each(?))`,
		tenant("mailbox"), strings.Join(columns, ", "))

	return source, string(b), nil
}

// QueryIDs returns the IDs of all messages matching the filter (nil matches every message) in the
// given order, newest first if there is none. The extra messages are not filtered.
func QueryIDs(filter *Filter, order []Sort, extra ...ExtraMessage) ([]string, error) {
	where := "1 = 1"
	args := []any{}

	if filter != nil {
		resolved, err := resolveMatches(*filter)
		if err != nil {
			return nil, err
		}
		where, args = filterSQL(resolved)
	}

	// an address is sorted by its name, or by its email address if it has none
	address := func(field, path string) string {
		json := metaSearchTextField(field)

		return fmt.Sprintf(`COALESCE(NULLIF(json_extract(%[1]s, '%[2]s.Name'), ''), json_extract(%[1]s, '%[2]s.Address'), '')`, json, path)
	}

	columns := map[string]string{
		SortReceived: "m.Created",
		SortSize:     "m.Size",
		SortFrom:     address("From", "$"),
		SortTo:       address("To", "$[0]"),
		SortSubject:  "IFNULL(json_extract(m.MetaSearchText, '$.Subject'), m.Subject)",
		SortRead:     "m.Read",
	}

	if len(order) == 0 {
		order = []Sort{{Field: SortReceived, Descending: true}}
	}

	orderBy := []string{}
	for _, s := range order {
		column, ok := columns[s.Field]
		if !ok {
			return nil, fmt.Errorf("unknown sort field %q", s.Field)
		}
		if s.Descending {
			column += " DESC"
		}
		orderBy = append(orderBy, column)
	}
	// the order is the same every time, even for messages which compare as equal
	orderBy = append(orderBy, "m.ID")

	source := tenant("mailbox")
	if len(extra) > 0 {
		s, arg, err := extraSource(extra)
		if err != nil {
			return nil, err
		}
		source, args = s, append([]any{arg}, args...)
	}

	query := fmt.Sprintf(`SELECT m.ID FROM %s m WHERE %s ORDER BY %s`, source, where, strings.Join(orderBy, ", ")) // #nosec

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}

	dbLastAction.touch()

	return ids, rows.Err()
}

// resolveMatches returns a copy of the filter with the messages found which its Match conditions
// match. Each message is read once, however many of these there are.
func resolveMatches(filter Filter) (Filter, error) {
	matches := []*Filter{}

	var copyTree func(f Filter) Filter
	copyTree = func(f Filter) Filter {
		conditions := make([]Filter, len(f.Conditions))
		for i, c := range f.Conditions {
			conditions[i] = copyTree(c)
			if conditions[i].Match != nil {
				matches = append(matches, &conditions[i])
			}
		}
		f.Conditions = conditions

		return f
	}

	root := copyTree(filter)
	if root.Match != nil {
		matches = append(matches, &root)
	}
	if len(matches) == 0 {
		return root, nil
	}

	// all of the IDs are read first, as the database has a single connection
	ids, err := QueryIDs(nil, nil)
	if err != nil {
		return root, err
	}

	for _, id := range ids {
		raw, err := GetMessageRaw(id)
		if err != nil {
			// most likely it has just been deleted
			logger.Log().Debugf("[db] cannot search message %s: %s", id, err.Error())
			continue
		}
		for _, f := range matches {
			if f.Match(raw) {
				f.matched = append(f.matched, id)
			}
		}
	}

	return root, nil
}

// filterSQL returns the SQL condition of a filter, and its arguments
func filterSQL(f Filter) (string, []any) {
	args := []any{}

	if f.Operator != "" {
		parts := []string{}
		for _, c := range f.Conditions {
			s, a := filterSQL(c)
			parts = append(parts, s)
			args = append(args, a...)
		}

		switch f.Operator {
		case FilterOr:
			if len(parts) == 0 {
				return "1 = 0", args
			}
			return "(" + strings.Join(parts, " OR ") + ")", args
		case FilterNot:
			// none of the conditions match
			if len(parts) == 0 {
				return "1 = 1", args
			}
			return "NOT (" + strings.Join(parts, " OR ") + ")", args
		default:
			if len(parts) == 0 {
				return "1 = 1", args
			}
			return "(" + strings.Join(parts, " AND ") + ")", args
		}
	}

	if f.Nothing {
		return "1 = 0", args
	}

	parts := []string{"1 = 1"}

	like := func(column, value string) {
		parts = append(parts, column+` LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escLikeChars(value)+"%")
	}

	for _, text := range []string{f.Text, f.Body} {
		if v := cleanString(text); v != "" {
			like("IFNULL(m.SearchText, '')", v)
		}
	}

	for _, field := range []struct{ name, value string }{{"From", f.From}, {"To", f.To}, {"Cc", f.Cc}, {"Bcc", f.Bcc}} {
		if v := cleanString(field.value); v != "" {
			like(metaSearchTextField(field.name), escJSONChars(v))
		}
	}

	if v := foldCase(f.Subject); v != "" {
		like("IFNULL(json_extract(m.MetaSearchText, '$.Subject'), IFNULL(m.Subject, ''))", v)
	}

	compare := func(condition string, value any) {
		parts = append(parts, condition)
		args = append(args, value)
	}

	if f.Match != nil {
		// a single argument, as there can be more IDs than a statement can have arguments
		b, _ := json.Marshal(append([]string{}, f.matched...))
		compare("m.ID IN (SELECT value FROM json_each(?))", string(b))
	}

	if f.Before != nil {
		compare("m.Created < ?", f.Before.UnixMilli())
	}
	if f.After != nil {
		compare("m.Created >= ?", f.After.UnixMilli())
	}
	if f.MinSize != nil {
		compare("m.Size >= ?", *f.MinSize)
	}
	if f.MaxSize != nil {
		compare("m.Size < ?", *f.MaxSize)
	}
	if f.HasAttachment != nil {
		if *f.HasAttachment {
			parts = append(parts, "m.Attachments > 0")
		} else {
			parts = append(parts, "m.Attachments = 0")
		}
	}
	if f.Read != nil {
		if *f.Read {
			parts = append(parts, "m.Read = 1")
		} else {
			parts = append(parts, "m.Read = 0")
		}
	}

	return "(" + strings.Join(parts, " AND ") + ")", args
}

// Summaries returns the summaries (without tags) of the messages which exist, keyed by ID
func Summaries(ids []string) (map[string]MessageSummary, error) {
	results := map[string]MessageSummary{}

	for _, chunk := range chunkBy(ids, maxSQLVariables) {
		if len(chunk) == 0 {
			continue
		}

		query := fmt.Sprintf(`SELECT Created, ID, MessageID, Subject, Metadata, Size, Attachments, Read, Snippet FROM %s WHERE ID IN %s`, tenant("mailbox"), inPlaceholders(len(chunk))) // #nosec

		rows, err := db.QueryContext(context.Background(), query, idArgs(chunk)...)
		if err != nil {
			return nil, err
		}

		if err := scanSummaries(rows, results); err != nil {
			return nil, err
		}
	}

	dbLastAction.touch()

	return results, nil
}

func scanSummaries(rows *sql.Rows, results map[string]MessageSummary) error {
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var created, size float64 // use float64 for rqlite compatibility
		var id, messageID, subject, metadata, snippet string
		var attachments, read int

		if err := rows.Scan(&created, &id, &messageID, &subject, &metadata, &size, &attachments, &read, &snippet); err != nil {
			return err
		}

		m := MessageSummary{}
		if err := json.Unmarshal([]byte(metadata), &m); err != nil {
			logger.Log().Errorf("[json] %s", err.Error())
		}

		m.Created = time.UnixMilli(int64(created))
		m.ID = id
		m.MessageID = messageID
		m.Subject = subject
		m.Size = uint64(size)
		m.Attachments = attachments
		m.Read = read == 1
		m.Snippet = snippet

		results[id] = m
	}

	return rows.Err()
}
