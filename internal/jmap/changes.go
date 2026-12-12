package jmap

import (
	"strconv"
	"strings"

	"github.com/ziembor/mailpit/internal/logger"
	"github.com/ziembor/mailpit/internal/shortuuid"
	"github.com/ziembor/mailpit/internal/storage"
)

// A state is the position in two logs: that of the captured messages, which is in the database, and
// that of what is only in memory, which starts again with each process. It is written as
// "<log>-<position>.<epoch>-<position>". All types of object share it.

const (
	typeEmail      = "Email"
	typeMailbox    = "Mailbox"
	typeThread     = "Thread"
	typeIdentity   = "Identity"
	typeSubmission = "EmailSubmission"
	// changes when a message arrives (RFC 8621 section 1.5)
	typeDelivery = "EmailDelivery"

	// the most changes to what is in memory which are kept
	memoryLogSize = 10000
)

var memoryEpoch = shortuuid.New()

// memoryChange is a change to an email or a submission which is in memory
type memoryChange struct {
	seq        uint64
	id         string
	kind       storage.ChangeKind
	submission bool
	mailboxes  []string // those which an email was or is in
}

type cursor struct {
	db, memory uint64
}

// record adds to the log. The lock must be held.
func (s *memoryStore) record(c memoryChange) {
	s.seq++
	c.seq = s.seq
	s.log = append(s.log, c)
	if len(s.log) > memoryLogSize {
		s.log = s.log[len(s.log)-memoryLogSize:]
	}
	storage.NotifyChange()
}

// recordItem logs a change to an item, if it is an email. The lock must be held.
func (s *memoryStore) recordItem(i *item, kind storage.ChangeKind, mailboxes ...string) {
	if i.mailbox == "" {
		return
	}
	s.record(memoryChange{id: i.id, kind: kind, mailboxes: append(mailboxes, i.mailbox)})
}

// since returns the changes to what is in memory after the position, if they are still known
func (s *memoryStore) since(position uint64) ([]memoryChange, bool) {
	s.Lock()
	defer s.Unlock()

	s.purge(-1)

	if position > s.seq || position < s.seq-uint64(len(s.log)) {
		return nil, false
	}

	return append([]memoryChange{}, s.log[len(s.log)-int(s.seq-position):]...), true // #nosec G115 -- at most len(s.log), checked above
}

func (s *memoryStore) position() uint64 {
	s.Lock()
	defer s.Unlock()

	s.purge(-1)

	return s.seq
}

func formatState(log string, c cursor) string {
	return log + "-" + strconv.FormatUint(c.db, 10) + "." + memoryEpoch + "-" + strconv.FormatUint(c.memory, 10)
}

func currentState() (cursor, string) {
	memorySeq := memory.position()

	log, seq, err := storage.ChangeLogPosition()
	if err != nil {
		logger.Log().Errorf("[jmap] %s", err.Error())
		// a state which nothing matches
		log = shortuuid.New()
	}

	c := cursor{db: seq, memory: memorySeq}

	return c, formatState(log, c)
}

// state changes whenever the captured messages, or anything in memory, does
func state() string {
	_, s := currentState()

	return s
}

// parseState returns the position of a state which was given out, if it can still be used
func parseState(s string) (cursor, bool) {
	log, _, err := storage.ChangeLogPosition()
	if err != nil {
		logger.Log().Errorf("[jmap] %s", err.Error())
		return cursor{}, false
	}

	captured, inMemory, _ := strings.Cut(s, ".")
	logID, dbPosition, _ := strings.Cut(captured, "-")
	epoch, memoryPosition, _ := strings.Cut(inMemory, "-")

	c := cursor{}
	var err1, err2 error
	c.db, err1 = strconv.ParseUint(dbPosition, 10, 64)
	c.memory, err2 = strconv.ParseUint(memoryPosition, 10, 64)

	if logID != log || err1 != nil || err2 != nil {
		return c, false
	}

	// what an earlier process had in memory is lost, which only matters if it had anything
	if epoch != memoryEpoch && c.memory != 0 {
		return c, false
	}

	return c, true
}

// logEntry is a change from either log, as the changes to objects which it causes
type logEntry struct {
	at      cursor // the position after it
	added   bool   // a message has arrived
	effects map[string][]effect
}

type effect struct {
	id   string
	kind storage.ChangeKind
}

// entries returns what has happened since the position, if it is still known
func entries(since cursor) ([]logEntry, bool) {
	captured, ok, err := storage.ChangesSince(since.db)
	if err != nil {
		logger.Log().Errorf("[jmap] %s", err.Error())
	}
	if !ok {
		return nil, false
	}
	inMemory, ok := memory.since(since.memory)
	if !ok {
		return nil, false
	}

	out := []logEntry{}
	at := since

	emailEffects := func(id string, kind storage.ChangeKind, mailboxes []string) map[string][]effect {
		e := map[string][]effect{typeEmail: {{id, kind}}}
		for _, m := range mailboxes {
			e[typeMailbox] = append(e[typeMailbox], effect{m, storage.MessageUpdated})
		}
		// a thread is one email, which never changes
		if kind != storage.MessageUpdated {
			e[typeThread] = []effect{{threadPrefix + id, kind}}
		}

		return e
	}

	for _, c := range captured {
		at.db = c.Seq
		out = append(out, logEntry{at: at, added: c.Kind == storage.MessageAdded, effects: emailEffects(c.ID, c.Kind, []string{inboxID})})
	}

	for _, c := range inMemory {
		at.memory = c.seq
		e := logEntry{at: at}
		if c.submission {
			e.effects = map[string][]effect{typeSubmission: {{c.id, c.kind}}}
		} else {
			e.effects = emailEffects(c.id, c.kind, c.mailboxes)
		}
		out = append(out, e)
	}

	return out, true
}

// changeSet combines the changes to the objects of one type
type changeSet struct {
	kinds map[string]storage.ChangeKind
	order []string
}

// add includes the effects, unless there would then be more objects than the maximum
func (s *changeSet) add(effects []effect, maximum int) bool {
	more := map[string]bool{}
	for _, e := range effects {
		if _, ok := s.kinds[e.id]; !ok {
			more[e.id] = true
		}
	}
	if maximum > 0 && len(s.kinds)+len(more) > maximum {
		return false
	}

	if s.kinds == nil {
		s.kinds = map[string]storage.ChangeKind{}
	}
	for _, e := range effects {
		before, ok := s.kinds[e.id]
		switch {
		case !ok:
			s.kinds[e.id] = e.kind
			s.order = append(s.order, e.id)
		case before == storage.MessageAdded && e.kind == storage.MessageDeleted:
			// the client never needs to know of it
			delete(s.kinds, e.id)
		case before == storage.MessageUpdated:
			s.kinds[e.id] = e.kind
		}
	}

	return true
}

func (s *changeSet) ids(kind storage.ChangeKind) []string {
	out := []string{}
	for _, id := range s.order {
		if k, ok := s.kinds[id]; ok && k == kind {
			out = append(out, id)
		}
	}

	return out
}

// changes is the Foo/changes method of a type
func changes(objectType string) func([]byte) (any, error) {
	return func(args []byte) (any, error) {
		a := struct {
			AccountID  string `json:"accountId"`
			SinceState string `json:"sinceState"`
			MaxChanges *int   `json:"maxChanges"`
		}{}
		if err := decodeArgs(args, &a); err != nil {
			return nil, err
		}
		if err := checkAccount(a.AccountID); err != nil {
			return nil, err
		}

		maximum := maxObjectsInGet
		if a.MaxChanges != nil {
			if *a.MaxChanges <= 0 {
				return nil, invalidArguments("maxChanges must be greater than zero")
			}
			maximum = min(maximum, *a.MaxChanges)
		}

		since, ok := parseState(a.SinceState)
		if !ok {
			return nil, fail("cannotCalculateChanges", "")
		}
		log, ok := entries(since)
		if !ok {
			return nil, fail("cannotCalculateChanges", "")
		}

		set := changeSet{}
		reached, more := since, false
		for _, e := range log {
			if !set.add(e.effects[objectType], maximum) {
				more = true
				break
			}
			reached = e.at
		}
		// a single change affects more objects than may be returned
		if more && reached == since {
			return nil, fail("cannotCalculateChanges", "maxChanges is too small")
		}

		id, _, err := storage.ChangeLogPosition()
		if err != nil {
			return nil, err
		}
		newState := formatState(id, reached)

		res := object{
			"accountId":      accountID,
			"oldState":       a.SinceState,
			"newState":       newState,
			"hasMoreChanges": more,
			"created":        set.ids(storage.MessageAdded),
			"updated":        set.ids(storage.MessageUpdated),
			"destroyed":      set.ids(storage.MessageDeleted),
		}
		if objectType == typeMailbox {
			// mailboxes cannot be changed, so it is only ever their counts which do
			res["updatedProperties"] = []string{"totalEmails", "unreadEmails", "totalThreads", "unreadThreads"}
		}

		return res, nil
	}
}
