package jmap

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/ziembor/mailpit/config"
	"github.com/ziembor/mailpit/internal/storage"
)

type getArgs struct {
	AccountID  string    `json:"accountId"`
	IDs        *[]string `json:"ids"`
	Properties []string  `json:"properties"`
}

type getResponse struct {
	AccountID string   `json:"accountId"`
	State     string   `json:"state"`
	List      []object `json:"list"`
	NotFound  []string `json:"notFound"`
}

type object = map[string]any

// selectProperties returns only the wanted properties of an object, and always its ID. All of them are
// wanted if none are listed.
func selectProperties(o object, properties []string) (object, error) {
	if properties == nil {
		return o, nil
	}

	out := object{"id": o["id"]}
	for _, p := range properties {
		v, ok := o[p]
		if !ok {
			return nil, invalidArguments("unknown property " + p)
		}
		out[p] = v
	}

	return out, nil
}

// mailboxes are all there are, in their sort order
var mailboxes = []struct{ id, name string }{{inboxID, "Inbox"}, {draftsID, "Drafts"}, {sentID, "Sent"}}

func mailbox(id string) (object, bool) {
	n := slices.IndexFunc(mailboxes, func(m struct{ id, name string }) bool { return m.id == id })
	if n < 0 {
		return nil, false
	}

	var total, unread uint64
	if id == inboxID {
		total, unread = storage.CountTotal(), storage.CountUnread()
	} else {
		for _, i := range memory.emails(id) {
			total++
			if !i.keywords["$seen"] {
				unread++
			}
		}
	}

	captured := id == inboxID

	return object{
		"id":            id,
		"name":          mailboxes[n].name,
		"parentId":      nil,
		"role":          id,
		"sortOrder":     (n + 1) * 10,
		"totalEmails":   total,
		"unreadEmails":  unread,
		"totalThreads":  total,
		"unreadThreads": unread,
		"isSubscribed":  true,
		"myRights": map[string]bool{
			"mayReadItems":   true,
			"mayAddItems":    !captured || !config.DemoMode,
			"mayRemoveItems": true,
			"maySetSeen":     true,
			"maySetKeywords": !captured,
			"mayCreateChild": false,
			"mayRename":      false,
			"mayDelete":      false,
			"maySubmit":      !config.DemoMode,
		},
	}, true
}

func mailboxGet(args []byte) (any, error) {
	a := getArgs{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}

	res := getResponse{AccountID: accountID, State: state(), List: []object{}, NotFound: []string{}}

	ids := []string{inboxID, draftsID, sentID}
	if a.IDs != nil {
		ids = *a.IDs
	}
	if len(ids) > maxObjectsInGet {
		return nil, fail("requestTooLarge", "too many ids")
	}

	for _, id := range ids {
		m, ok := mailbox(id)
		if !ok {
			res.NotFound = append(res.NotFound, id)
			continue
		}
		o, err := selectProperties(m, a.Properties)
		if err != nil {
			return nil, err
		}
		res.List = append(res.List, o)
	}

	return res, nil
}

func mailboxQuery(args []byte) (any, error) {
	a := struct {
		AccountID      string                     `json:"accountId"`
		Filter         map[string]json.RawMessage `json:"filter"`
		Sort           []comparator               `json:"sort"`
		SortAsTree     bool                       `json:"sortAsTree"`
		FilterAsTree   bool                       `json:"filterAsTree"`
		Position       int                        `json:"position"`
		Anchor         *string                    `json:"anchor"`
		AnchorOffset   int                        `json:"anchorOffset"`
		Limit          *int                       `json:"limit"`
		CalculateTotal bool                       `json:"calculateTotal"`
	}{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkAccount(a.AccountID); err != nil {
		return nil, err
	}

	sorted, err := sortMailboxes(a.Sort)
	if err != nil {
		return nil, err
	}

	ids := []string{}

	for _, m := range sorted {
		matches := true
		for key, raw := range a.Filter {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, invalidArguments(err.Error())
			}

			switch key {
			case "parentId":
				matches = matches && v == nil
			case "name":
				s, _ := v.(string)
				matches = matches && strings.Contains(strings.ToLower(m.name), strings.ToLower(s))
			case "role":
				matches = matches && v == m.id
			case "hasAnyRole", "isSubscribed":
				matches = matches && v == true
			default:
				return nil, fail("unsupportedFilter", key)
			}
		}
		if matches {
			ids = append(ids, m.id)
		}
	}

	return paginate(ids, pageArgs{a.Position, a.Anchor, a.AnchorOffset, a.Limit, a.CalculateTotal}, len(ids))
}

// sortMailboxes returns the mailboxes in the wanted order, which is that of sortOrder if none is given
func sortMailboxes(comparators []comparator) ([]struct{ id, name string }, error) {
	for _, c := range comparators {
		if c.Property != "name" && c.Property != "sortOrder" {
			return nil, fail("unsupportedSort", c.Property)
		}
		if c.Collation != "" && c.Collation != "i;ascii-casemap" {
			return nil, fail("unsupportedSort", "unknown collation "+c.Collation)
		}
	}

	out := slices.Clone(mailboxes)
	position := func(id string) int {
		return slices.IndexFunc(mailboxes, func(m struct{ id, name string }) bool { return m.id == id })
	}

	slices.SortStableFunc(out, func(a, b struct{ id, name string }) int {
		for _, c := range comparators {
			n := cmp.Compare(position(a.id), position(b.id))
			if c.Property == "name" {
				n = cmp.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
			}
			if c.IsAscending != nil && !*c.IsAscending {
				n = -n
			}
			if n != 0 {
				return n
			}
		}

		return 0
	})

	return out, nil
}

type pageArgs struct {
	position       int
	anchor         *string
	anchorOffset   int
	limit          *int
	calculateTotal bool
}

// paginate returns the response of a query for the wanted part of all the matching IDs
func paginate(ids []string, a pageArgs, maxLimit int) (object, error) {
	total := len(ids)
	position := a.position

	if a.anchor != nil {
		position = -1
		for i, id := range ids {
			if id == *a.anchor {
				position = max(i+a.anchorOffset, 0)
				break
			}
		}
		if position < 0 {
			return nil, fail("anchorNotFound", "")
		}
	} else if position < 0 {
		position = max(total+position, 0)
	}
	position = min(position, total)

	limit := maxLimit
	if a.limit != nil {
		if *a.limit < 0 {
			return nil, invalidArguments("limit cannot be negative")
		}
		limit = min(*a.limit, maxLimit)
	}

	res := object{
		"accountId":           accountID,
		"queryState":          state(),
		"canCalculateChanges": false,
		"position":            position,
		"ids":                 ids[position:min(total, position+limit)],
	}
	if a.calculateTotal {
		res["total"] = total
	}
	// tell the client when it is given less than it asked for
	if (a.limit == nil && total-position > limit) || (a.limit != nil && *a.limit > maxLimit) {
		res["limit"] = limit
	}

	return res, nil
}

func queryChanges(args []byte) (any, error) {
	return nil, fail("cannotCalculateChanges", "")
}
