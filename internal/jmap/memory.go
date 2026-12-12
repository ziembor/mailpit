package jmap

import (
	"slices"
	"sync"
	"time"

	"github.com/jhillyerd/enmime/v2"
	"github.com/ziembor/mailpit/config"
	"github.com/ziembor/mailpit/internal/shortuuid"
	"github.com/ziembor/mailpit/internal/storage"
)

// Mailpit only stores captured messages, so uploads, drafts and sent emails are kept in memory.
// They are not shown in the web UI, expire, make way for newer ones and are lost on a restart.

const (
	draftsID = "drafts"
	sentID   = "sent"

	// message IDs do not have a hyphen after these, so the IDs cannot be mistaken for them
	draftPrefix  = "draft-"
	uploadPrefix = "upload-"
)

var (
	// how long an item is kept after it was last written
	itemTTL = time.Hour
	// the most items which are kept
	maxItems = 500
	// the most bytes which are kept, if it is not less than two of the largest uploads
	minMemoryBytes = 100 << 20
)

// item is an upload, or an email if it has a mailbox. Once stored, its maps are never changed, so
// a copy of it can be used without the lock.
type item struct {
	id        string
	mailbox   string
	keywords  map[string]bool
	mediaType string
	data      []byte
	env       *enmime.Envelope
	received  time.Time
	written   time.Time
}

type memoryStore struct {
	sync.Mutex
	items []*item // oldest first
	bytes int

	log []memoryChange // oldest first
	seq uint64         // the number of the latest change
}

var memory memoryStore

func memoryLimit() int {
	return max(minMemoryBytes, 2*UploadLimit())
}

// UploadLimit is the largest file which can be uploaded, in bytes
func UploadLimit() int {
	if config.MaxMessageSize > 0 {
		return config.MaxMessageSize << 20
	}

	return 50 << 20
}

// purge removes what has expired, and then the oldest until there is room for another of the size.
// The lock must be held.
func (s *memoryStore) purge(size int) {
	s.items = slices.DeleteFunc(s.items, func(i *item) bool {
		if time.Since(i.written) < itemTTL {
			return false
		}
		s.bytes -= len(i.data)
		s.recordItem(i, storage.MessageDeleted)

		return true
	})

	for size >= 0 && len(s.items) > 0 && (len(s.items) >= maxItems || s.bytes+size > memoryLimit()) {
		s.bytes -= len(s.items[0].data)
		s.recordItem(s.items[0], storage.MessageDeleted)
		s.items = s.items[1:]
	}
}

func (s *memoryStore) add(prefix string, i item) item {
	s.Lock()
	defer s.Unlock()

	s.purge(len(i.data))

	i.id = prefix + shortuuid.New()
	i.written = time.Now()
	s.items = append(s.items, &i)
	s.bytes += len(i.data)

	s.recordItem(&i, storage.MessageAdded)

	return i
}

func (s *memoryStore) get(id string) (item, bool) {
	s.Lock()
	defer s.Unlock()

	s.purge(-1)

	for _, i := range s.items {
		if i.id == id {
			return *i, true
		}
	}

	return item{}, false
}

// emails returns the emails of a mailbox, or all of them if it is blank, newest first
func (s *memoryStore) emails(mailbox string) []item {
	s.Lock()
	defer s.Unlock()

	s.purge(-1)

	out := []item{}
	for _, i := range slices.Backward(s.items) {
		if i.mailbox != "" && (mailbox == "" || i.mailbox == mailbox) {
			out = append(out, *i)
		}
	}
	slices.SortStableFunc(out, func(a, b item) int { return b.received.Compare(a.received) })

	return out
}

func (s *memoryStore) update(id, mailbox string, keywords map[string]bool) bool {
	s.Lock()
	defer s.Unlock()

	for _, i := range s.items {
		if i.id == id {
			before := i.mailbox
			i.mailbox, i.keywords, i.written = mailbox, keywords, time.Now()
			s.recordItem(i, storage.MessageUpdated, before)

			return true
		}
	}

	return false
}

func (s *memoryStore) remove(id string) bool {
	s.Lock()
	defer s.Unlock()

	for n, i := range s.items {
		if i.id == id {
			s.bytes -= len(i.data)
			s.items = slices.Delete(s.items, n, n+1)
			s.recordItem(i, storage.MessageDeleted)

			return true
		}
	}

	return false
}
