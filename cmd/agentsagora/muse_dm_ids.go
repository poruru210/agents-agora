package main

import (
	"net/http"
	"sort"
)

// This is the two-member deployment's exact incoming scope, not a generic inbox.
const museIDs = "list_muse_dm_ids"
const musePageMax = 50

func museIDsAllowed(member string) bool { return member == "dot" && canUse(member, chTeam) }
func museIDsDescriptor() tool {
	return tool{museIDs, "List IDs only for private Muse-to-Dot team messages after since, without marking them delivered. Does not return message text.", obj(map[string]any{
		"since": map[string]any{"type": "integer", "minimum": 0},
		"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": musePageMax},
	}, "since", "limit")}
}
func (sv *server) museIDsPage(member string, since int64, limit int) (map[string]any, callAudit) {
	if !museIDsAllowed(member) {
		return nil, callAudit{err: errCode(http.StatusForbidden, "not allowed")}
	}
	if since < 0 || limit < 1 || limit > musePageMax {
		return nil, callAudit{err: errCode(http.StatusBadRequest, "invalid page")}
	}
	names := currentNames()
	s := sv.store
	s.mu.Lock()
	defer s.mu.Unlock()
	start := sort.Search(len(s.msgs), func(i int) bool { return s.msgs[i].ID > since })
	ids := make([]int64, 0, limit)
	more := false
	for _, line := range s.msgs[start:] {
		if line.Channel != chTeam {
			continue
		}
		m := names.showMsg(line)
		if m.To != member || m.From != "muse" {
			continue
		}
		if len(ids) == limit {
			more = true
			break
		}
		ids = append(ids, m.ID)
	}
	next := since
	if len(ids) > 0 {
		next = ids[len(ids)-1]
	}
	// No sv.delivered / afterWrite: discovering an ID is not reading its body.
	return map[string]any{"message_ids": ids, "next_since": next, "more": more}, callAudit{Channel: chTeam}
}
