package jmap

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ziembor/mailpit/internal/storage"
)

// Push over an event source (RFC 8620 section 7.3). Push subscriptions are not supported, as they
// would make Mailpit send requests to URLs which clients give.

var (
	// streams limits the number of event sources which are open, as each holds a connection
	streams = make(chan struct{}, 10)

	// changes are collected for this long before they are sent, so that many of them make one event
	pushDelay = 250 * time.Millisecond

	minPing, maxPing = 5 * time.Second, 5 * time.Minute

	// how long a client has to accept an event
	pushTimeout = 30 * time.Second
)

var pushTypes = []string{typeEmail, typeDelivery, typeMailbox, typeThread, typeIdentity, typeSubmission}

// changedTypes returns the types which have changed between a position and the current one, which
// it also returns
func changedTypes(since cursor, ok bool) (map[string]string, cursor, string) {
	now, current := currentState()

	var log []logEntry
	if ok {
		log, ok = entries(since)
	}

	changed := map[string]string{}

	if !ok {
		// what has changed is not known, so anything may have
		for _, t := range pushTypes {
			changed[t] = current
		}

		return changed, now, current
	}

	reached, delivered := since, false
	sets := map[string]*changeSet{}
	for _, e := range log {
		reached = e.at
		delivered = delivered || e.added
		for t, effects := range e.effects {
			if sets[t] == nil {
				sets[t] = &changeSet{}
			}
			sets[t].add(effects, 0)
		}
	}

	id, _, _ := strings.Cut(current, "-")
	state := formatState(id, reached)

	for t, set := range sets {
		if len(set.kinds) > 0 {
			changed[t] = state
		}
	}
	if delivered {
		changed[typeDelivery] = state
	}

	return changed, reached, state
}

// EventSourceHandler sends an event whenever the state of the account changes
func EventSourceHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	types := pushTypes
	if t := q.Get("types"); t != "" && t != "*" {
		types = strings.Split(t, ",")
	}

	closeAfter := q.Get("closeafter")
	if closeAfter != "" && closeAfter != "no" && closeAfter != "state" {
		problem(w, http.StatusBadRequest, "invalidArguments", "closeafter must be state or no", "")
		return
	}

	ping := time.Duration(0)
	if p := q.Get("ping"); p != "" {
		seconds, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			problem(w, http.StatusBadRequest, "invalidArguments", "ping must be a number of seconds", "")
			return
		}
		if seconds > 0 {
			ping = min(max(time.Duration(seconds)*time.Second, minPing), maxPing)
		}
	}

	select {
	case streams <- struct{}{}:
		defer func() { <-streams }()
	default:
		problem(w, http.StatusTooManyRequests, "limit", "too many event sources are open", "maxEventSources")
		return
	}

	rc := http.NewResponseController(w)

	// the connection stays open for longer than the server allows other responses, so only
	// sending has a time limit
	send := func(event string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(pushTimeout))
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()

		if _, err := fmt.Fprint(w, event); err != nil { // #nosec G705 -- a text/event-stream of values made here
			return false
		}

		return rc.Flush() == nil
	}

	// taken before the state, so that nothing is missed
	changed := storage.Changed()
	since, _ := currentState()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	// ask proxies such as nginx not to hold events back
	w.Header().Set("X-Accel-Buffering", "no")

	if !send(": connected\n\n") {
		return
	}

	// sendState sends what has changed since the position, and returns whether to carry on
	sendState := func(from cursor, ok bool) bool {
		all, reached, state := changedTypes(from, ok)
		since = reached

		wanted := map[string]string{}
		for t, s := range all {
			if slices.Contains(types, t) {
				wanted[t] = s
			}
		}
		if len(wanted) == 0 {
			return true
		}

		data, err := json.Marshal(object{"@type": "StateChange", "changed": object{accountID: wanted}})
		if err != nil {
			return false
		}

		return send("id: "+state+"\nevent: state\ndata: "+string(data)+"\n\n") && closeAfter != "state"
	}

	// a client which reconnects is told what it has missed
	if last := r.Header.Get("Last-Event-ID"); last != "" && last != state() {
		if from, ok := parseState(last); !sendState(from, ok) {
			return
		}
	}

	var pings <-chan time.Time
	if ping > 0 {
		ticker := time.NewTicker(ping)
		defer ticker.Stop()
		pings = ticker.C
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-pings:
			if !send(fmt.Sprintf("event: ping\ndata: {\"interval\":%d}\n\n", int(ping.Seconds()))) {
				return
			}
		case <-changed:
			select {
			case <-r.Context().Done():
				return
			case <-time.After(pushDelay):
			}

			changed = storage.Changed()
			if !sendState(since, true) {
				return
			}
		}
	}
}
