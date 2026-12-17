package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const dmEvent = "agora.dm.received"

type subscription struct {
	ID, Owner, Channel, From string
	Credential               string
	Delivery                 eventDelivery
	Expires, Verified        time.Time
	Since                    int64
}

type eventHub struct {
	sv                 *server
	member, host, path string
	client             *http.Client
	mu                 sync.Mutex
	subs               map[string]subscription
}

// A revoked or rotated member credential must not leave a live callback behind.
func (ts *tokenStore) eventCredential(member string) string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.reload() != nil || len(ts.hashes[member]) == 0 {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(ts.hashes[member]))
}

func openEvents(sv *server, member, host string) (*eventHub, error) {
	if sv.tokens.eventCredential(member) == "" || !strings.Contains(host, ".") || strings.ContainsAny(host, ":/@?# \\") {
		return nil, errors.New("MCP Events requires a member with a token and an exact callback hostname")
	}
	h := &eventHub{sv: sv, member: member, host: host, path: filepath.Join(stateDir(), "mcp-events.json"), client: webhookClient(), subs: map[string]subscription{}}
	data, err := os.ReadFile(h.path)
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &h.subs) != nil || h.subs == nil {
		return nil, errors.New("invalid MCP Events state")
	}
	for k, s := range h.subs {
		if k != s.ID || s.Owner != member || !s.Delivery.valid(host) {
			return nil, errors.New("MCP Events state does not match configured owner or host")
		}
	}
	return h, nil
}

// Commit the new cursor together with the subscription. A failed write leaves
// the old cursor in memory, so a retry always uses the same event ID.
func (h *eventHub) save(id string, s *subscription) error {
	next := maps.Clone(h.subs)
	if s == nil {
		delete(next, id)
	} else {
		next[id] = *s
	}
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err = writeFile0600(h.path, b); err != nil {
		return err
	}
	h.subs = next
	return nil
}

func (h *eventHub) handle(req rpcReq) rpcResp {
	ok := func(v any) rpcResp { return rpcResp{JSONRPC: "2.0", ID: req.ID, Result: v} }
	bad := func() rpcResp { return rpcError(req.ID, -32602, "invalid event parameters") }
	failed := func() rpcResp { return rpcError(req.ID, -32603, "cannot persist event subscription") }
	switch req.Method {
	case "events/list":
		schema := obj(map[string]any{"channel": map[string]any{"type": "string", "enum": channelsOf(h.member)}, "from": pString("Optional sender name")})
		payload := obj(map[string]any{"message_id": map[string]any{"type": "integer"}, "channel": pString("Channel"), "from": pString("Sender")}, "message_id", "channel", "from")
		return ok(map[string]any{"events": []any{map[string]any{"name": dmEvent, "description": "A direct message addressed to this member. Read it with inbox.", "delivery": []string{"webhook"}, "inputSchema": schema, "payloadSchema": payload}}})
	case "events/unsubscribe":
		var p struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(req.Params, &p) != nil || p.ID == "" {
			return bad()
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, exists := h.subs[p.ID]; exists && h.save(p.ID, nil) != nil {
			return failed()
		}
		return ok(map[string]any{})
	}
	var p struct {
		Name      string
		Arguments map[string]string
		Delivery  eventDelivery
		Cursor    any
	}
	if json.Unmarshal(req.Params, &p) != nil || p.Name != dmEvent || p.Cursor != nil || !p.Delivery.valid(h.host) {
		return bad()
	}
	for k, v := range p.Arguments {
		if v == "" || (k != "from" && k != "channel") {
			return bad()
		}
	}
	ch, from := p.Arguments["channel"], p.Arguments["from"]
	if ch != "" && (!canUse(h.member, ch) || (from != "" && !canUse(from, ch))) {
		return bad()
	}
	identity, _ := json.Marshal([]string{h.member, p.Delivery.URL, p.Name, ch, from})
	id := fmt.Sprintf("sub_%x", sha256.Sum256(identity))
	now := h.sv.now().UTC()
	credential := h.sv.tokens.eventCredential(h.member)
	if credential == "" {
		return bad()
	}
	s := subscription{
		ID: id, Owner: h.member, Credential: credential, Channel: ch, From: from,
		Delivery: p.Delivery, Since: h.sv.store.lastID(),
		Expires: now.Add(7 * 24 * time.Hour), Verified: now,
	}
	h.mu.Lock()
	old, exists := h.subs[id]
	h.mu.Unlock()
	if exists && old.Credential == credential && old.Delivery == s.Delivery && now.Before(old.Verified.Add(time.Hour)) {
		s.Verified = old.Verified
	} else if !h.verify(s) {
		r := rpcError(req.ID, -32015, "callback verification failed")
		r.Error.Data = map[string]string{"reason": "challenge_failed"}
		return r
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur, found := h.subs[id]; found && cur.Credential == credential && now.Before(cur.Expires) {
		s.Since = cur.Since
	}
	if _, found := h.subs[id]; !found && len(h.subs) >= 16 {
		return rpcError(req.ID, -32000, "subscription limit reached")
	}
	if h.save(id, &s) != nil {
		return failed()
	}
	return ok(map[string]any{"id": id, "refreshBefore": s.Expires, "cursor": nil, "truncated": false})
}

func (h *eventHub) run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		h.deliver(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (h *eventHub) deliver(ctx context.Context) {
	h.mu.Lock()
	batch := maps.Clone(h.subs)
	h.mu.Unlock()
	for id, s := range batch {
		if ctx.Err() != nil {
			return
		}
		if !h.sv.now().Before(s.Expires) {
			h.mu.Lock()
			if h.subs[id] == s && h.save(id, nil) != nil {
				fmt.Fprintln(os.Stderr, "events: cannot remove expired subscription")
			}
			h.mu.Unlock()
			continue
		}
		last := h.sv.store.lastID()
		if s.Since >= last || s.Credential == "" || h.sv.tokens.eventCredential(s.Owner) != s.Credential {
			continue
		}
		next := s
		nt := currentNames()
		for n := s.Since + 1; n <= last; n++ {
			m, found := h.sv.store.get(n)
			if !found {
				break
			}
			m = nt.showMsg(m)
			if m.To == s.Owner && canUse(s.Owner, m.Channel) && (s.Channel == "" || m.Channel == s.Channel) && (s.From == "" || s.From == m.From) {
				h.mu.Lock()
				current := h.subs[id] == s
				h.mu.Unlock()
				if !current || !h.sv.now().Before(s.Expires) || ctx.Err() != nil || h.sv.tokens.eventCredential(s.Owner) != s.Credential {
					break
				}
				eid := fmt.Sprintf("%s_%d", id, n)
				payload := map[string]any{"eventId": eid, "name": dmEvent, "timestamp": m.TS, "cursor": nil, "data": map[string]any{"message_id": n, "channel": m.Channel, "from": m.From}}
				if !h.post(ctx, s, eid, payload, "") {
					fmt.Fprintf(os.Stderr, "events: delivery failed for message %d; retry pending\n", n)
					break
				}
			}
			next.Since = n
		}
		h.mu.Lock()
		if next != s && h.subs[id] == s && h.save(id, &next) != nil {
			fmt.Fprintln(os.Stderr, "events: cannot persist delivery progress")
		}
		h.mu.Unlock()
	}
}
