package jmap

import (
	"time"

	"github.com/jhillyerd/enmime/v2"
	"github.com/ziembor/mailpit/internal/storage"
)

// email is a captured message, or one which is only in memory
type email struct {
	id       string
	mailbox  string
	keywords map[string]bool
	size     uint64
	received time.Time
	preview  func() string
	raw      func() ([]byte, error)
	envelope func() (*enmime.Envelope, error)
	captured bool
}

func capturedEmail(m storage.MessageSummary) *email {
	keywords := map[string]bool{}
	if m.Read {
		keywords["$seen"] = true
	}

	return &email{
		id:       m.ID,
		mailbox:  inboxID,
		keywords: keywords,
		size:     m.Size,
		received: m.Created,
		preview:  func() string { return m.Snippet },
		raw:      func() ([]byte, error) { return storage.GetMessageRaw(m.ID) },
		envelope: func() (*enmime.Envelope, error) {
			env, _, err := storage.GetEnvelope(m.ID)
			return env, err
		},
		captured: true,
	}
}

func memoryEmail(i item) *email {
	return &email{
		id:       i.id,
		mailbox:  i.mailbox,
		keywords: i.keywords,
		size:     uint64(len(i.data)),
		received: i.received,
		preview:  func() string { return snippet(i.env) },
		raw:      func() ([]byte, error) { return i.data, nil },
		envelope: func() (*enmime.Envelope, error) { return i.env, nil },
	}
}

// lookupEmails returns those of the IDs which exist
func lookupEmails(ids []string) (map[string]*email, error) {
	out := map[string]*email{}
	captured := []string{}

	for _, id := range ids {
		if i, ok := memory.get(id); ok {
			if i.mailbox != "" {
				out[id] = memoryEmail(i)
			}
			continue
		}
		captured = append(captured, id)
	}

	found, err := storage.Summaries(captured)
	if err != nil {
		return nil, err
	}
	for id, m := range found {
		out[id] = capturedEmail(m)
	}

	return out, nil
}
