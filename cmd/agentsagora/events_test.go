package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

type webhookTestTransport func(*http.Request) (*http.Response, error)

func (fn webhookTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestEventsLifecycle(t *testing.T) {
	f := setup(t)
	var senders []string
	clock := fakeClock(f.sv, time.Now())
	rpc := func(member, method string, params any) map[string]any {
		t.Helper()
		status, body := f.req(t, "POST", "/mcp", f.tokens[member], map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if status != 200 {
			t.Fatalf("%s: HTTP %d", method, status)
		}
		return body
	}
	if rpc("alice", "events/list", nil)["error"] == nil {
		t.Fatal("events enabled by default")
	}
	key := []byte("0123456789abcdefghijklmnopqrstuv")
	var mu sync.Mutex
	var received []string
	var notifiedID float64
	checks := 0
	reject := true
	transport := webhookTestTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		id := r.Header.Get("webhook-id")
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(id + "." + r.Header.Get("webhook-timestamp") + "."))
		mac.Write(raw)
		if r.Header.Get("webhook-signature") != "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)) || r.Header.Get("X-MCP-Subscription-Id") == "" {
			t.Error("bad webhook signature or subscription")
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
		}
		w := httptest.NewRecorder()
		if body["type"] == "verification" {
			checks++
			if reject {
				w.WriteHeader(403)
			} else {
				json.NewEncoder(w).Encode(map[string]any{"challenge": body["challenge"]})
			}
		} else {
			received = append(received, id)
			senders = append(senders, body["data"].(map[string]any)["from"].(string))
			notifiedID = body["data"].(map[string]any)["message_id"].(float64)
			if body["eventId"] != id || body["name"] != dmEvent || strings.Contains(string(raw), "private text") {
				t.Error("unexpected event data")
			}
			if len(received) == 1 {
				w.WriteHeader(503)
			}
		}
		return w.Result(), nil
	})
	restart := func() {
		h, err := openEvents(f.sv, "alice", "hooks.example.org")
		if err != nil {
			t.Fatal(err)
		}
		h.client.Transport = transport
		f.sv.events = h
	}
	restart()
	if rpc("bob", "events/list", nil)["error"] == nil || rpc("alice", "events/list", nil)["result"] == nil {
		t.Fatal("wrong events visibility")
	}
	p := map[string]any{"name": dmEvent, "arguments": map[string]string{"channel": "team", "from": "bob"}, "delivery": eventDelivery{"webhook", "https://hooks.example.org/callback", "whsec_" + base64.StdEncoding.EncodeToString(key)}}
	if rpc("alice", "events/subscribe", p)["error"].(map[string]any)["code"] != float64(-32015) {
		t.Fatal("unverified subscription")
	}
	mu.Lock()
	reject = false
	mu.Unlock()
	subscribe := func() string {
		t.Helper()
		result := rpc("alice", "events/subscribe", p)["result"].(map[string]any)
		if _, err := time.Parse(time.RFC3339Nano, result["refreshBefore"].(string)); err != nil {
			t.Fatal(err)
		}
		return result["id"].(string)
	}
	call := func(member, tool string, args map[string]any) map[string]any {
		t.Helper()
		r := rpc(member, "tools/call", map[string]any{"name": tool, "arguments": args})["result"].(map[string]any)
		if r["isError"] != false {
			t.Fatalf("tool %s failed: %v", tool, r)
		}
		return r["structuredContent"].(map[string]any)
	}
	sendDM := func(sender, to string) {
		t.Helper()
		call(sender, "send", map[string]any{"channel": "team", "to": to, "text": "private text"})
	}
	sendDM("bob", "alice")
	id := subscribe()
	sendDM("bob", "carol")
	sendDM("bob", "all")
	sendDM("carol", "alice")
	sendDM("bob", "alice")
	if subscribe() != id {
		t.Fatal("refresh changed subscription ID")
	}
	f.sv.events.deliver(t.Context())
	restart()
	f.sv.events.deliver(t.Context())
	restart()
	f.sv.events.deliver(t.Context())
	mu.Lock()
	messageID := notifiedID
	mu.Unlock()
	inbox := call("alice", "inbox", map[string]any{"channel": "team", "from": "bob", "since": messageID - 1, "limit": 1})
	msg := inbox["messages"].([]any)[0].(map[string]any)
	if msg["id"] != messageID || msg["to"] != "alice" || msg["text"] != "private text" {
		t.Fatal("notification did not identify the DM")
	}
	call("alice", "send", map[string]any{"channel": "team", "to": "bob", "reply_to": messageID, "text": "reply"})
	replies := call("bob", "inbox", map[string]any{"channel": "team", "since": messageID, "from": "alice"})
	reply := replies["messages"].([]any)[0].(map[string]any)
	if reply["reply_to"] != messageID || reply["text"] != "reply" {
		t.Fatal("wrong thread")
	}
	if rpc("bob", "events/unsubscribe", map[string]string{"id": id})["error"] == nil {
		t.Fatal("other member unsubscribed")
	}
	if rpc("alice", "events/unsubscribe", map[string]string{"id": id})["error"] != nil {
		t.Fatal("unsubscribe failed")
	}
	restart()
	sendDM("bob", "alice")
	f.sv.events.deliver(t.Context())
	subscribe()
	advance(clock, 8*24*time.Hour)
	sendDM("bob", "alice")
	f.sv.events.deliver(t.Context())
	p["arguments"] = map[string]string{}
	subscribe()
	sendDM("bob", "all")
	sendDM("bob", "carol")
	sendDM("carol", "alice")
	sendDM("bob", "alice")
	f.sv.events.deliver(t.Context())
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 4 || len(senders) != 4 || senders[2] != "carol" || senders[3] != "bob" {
		t.Fatalf("unexpected delivery %v", senders)
	}
	if checks != 4 || received[0] != received[1] || !strings.HasSuffix(received[0], "_5") {
		t.Fatalf("checks=%d events=%v", checks, received)
	}
}

func TestEventDestinations(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1", "::ffff:10.0.0.1", "169.254.169.254", "192.168.1.1", "100.64.1.1", "fd00::1", "2001:db8::1", "0.0.0.0", "224.0.0.1"} {
		if publicCallbackIP(netip.MustParseAddr(ip)) {
			t.Error(ip)
		}
	}
	for _, u := range []string{"https://hooks.example.org.evil.invalid", "http://hooks.example.org", "https://x@hooks.example.org", "https://hooks.example.org:8080", "https://127.0.0.1"} {
		if (eventDelivery{"webhook", u, "whsec_" + strings.Repeat("A", 32)}).valid("hooks.example.org") {
			t.Error(u)
		}
	}
}
