package storage

import "testing"

func TestChangeLog(t *testing.T) {
	setup("")
	defer Close()

	defer func(size int) { changeLogSize = size }(changeLogSize)
	changeLogSize = 5

	// enabling it again does nothing
	for range 2 {
		if err := EnableChangeLog(); err != nil {
			t.Fatal(err)
		}
	}

	position := func() (string, uint64) {
		t.Helper()
		log, seq, err := ChangeLogPosition()
		if err != nil || log == "" {
			t.Fatalf("no position: %q %v", log, err)
		}

		return log, seq
	}
	since := func(seq uint64) []Change {
		t.Helper()
		changes, ok, err := ChangesSince(seq)
		if err != nil || !ok {
			t.Fatalf("no changes since %d: %v %v", seq, ok, err)
		}

		return changes
	}
	expect := func(from uint64, id string, kinds ...ChangeKind) {
		t.Helper()
		got := since(from)
		if len(got) != len(kinds) {
			t.Fatalf("got %v, want kinds %v", got, kinds)
		}
		for i, c := range got {
			if c.ID != id || c.Kind != kinds[i] {
				t.Errorf("got %v, want %s %v", got, id, kinds[i])
			}
		}
	}

	log, start := position()

	body := []byte("Subject: one\r\n\r\nbody\r\n")
	id, err := Store(&body, nil)
	if err != nil {
		t.Fatal(err)
	}
	// marking what is already unread changes nothing
	for _, fn := range []func([]string) error{MarkRead, MarkRead, MarkUnread, MarkUnread} {
		if err := fn([]string{id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := DeleteMessages([]string{id}); err != nil {
		t.Fatal(err)
	}
	expect(start, id, MessageAdded, MessageUpdated, MessageUpdated, MessageDeleted)

	for _, remove := range []func() error{
		func() error { return DeleteAllMessages() },
		func() error { return DeleteSearch("subject:two", "") },
	} {
		body := []byte("Subject: two\r\n\r\nbody\r\n")
		_, before := position()
		id, err := Store(&body, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := remove(); err != nil {
			t.Fatal(err)
		}
		expect(before, id, MessageAdded, MessageDeleted)
	}

	// only the latest are kept
	_, last := position()
	if got := since(last - 5); len(got) != 5 {
		t.Errorf("expected 5, got %d", len(got))
	}
	for _, seq := range []uint64{start, last - 6, last + 1} {
		if _, ok, err := ChangesSince(seq); ok || err != nil {
			t.Errorf("changes since %d should not be known: %v", seq, err)
		}
	}

	if now, _ := position(); now != log {
		t.Error("the log changed")
	}
}
