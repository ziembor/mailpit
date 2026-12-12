package storage

import "sync"

var (
	changedMu sync.Mutex
	changedCh = make(chan struct{})
)

// Changed returns a channel which is closed at the next change which is made to the messages by
// this process
func Changed() <-chan struct{} {
	changedMu.Lock()
	defer changedMu.Unlock()

	return changedCh
}

// NotifyChange wakes those which are waiting on Changed
func NotifyChange() {
	changedMu.Lock()
	defer changedMu.Unlock()

	close(changedCh)
	changedCh = make(chan struct{})
}

// bumpState records that the messages have changed
func bumpState() {
	NotifyChange()
}
