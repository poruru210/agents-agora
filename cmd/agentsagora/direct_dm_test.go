package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"
)

func directDMFixture(t *testing.T) *fixture {
	oldChannels, oldMembers := memberChannels, testMembers
	t.Cleanup(func() { memberChannels, testMembers = oldChannels, oldMembers })
	memberChannels = maps.Clone(memberChannels)
	memberChannels["dot"] = []string{chTeam}
	memberChannels["muse"] = []string{chTeam}
	testMembers = append(slices.Clone(testMembers), "muse", "dot")
	return setup(t)
}

func directArgs(channel, to, id, text string) map[string]any {
	return map[string]any{"channel": channel, "to": to, "operation_id": id, "text": text}
}

func committedID(t *testing.T, out map[string]any, replayed bool) int64 {
	t.Helper()
	if out["replayed"] != replayed {
		t.Fatalf("unexpected replay state %v", out)
	}
	return msgID(t, out["message"].(map[string]any))
}

func TestDirectDMGeneralAndMigration(t *testing.T) {
	f := directDMFixture(t)
	key := "operation-shared-001"
	// Exact historical JSONL shape written before send_dm existed. Seed the old
	// record without calling a retired API or mutating the production log.
	oldRow := []byte(`{"id":1,"ts":"2020-01-01T00:00:00+09:00","channel":"team","from":"dot","to":"muse","text":"old stored","operation_id":"operation-shared-001"}` + "\n")
	if err := os.WriteFile(f.sv.store.path, oldRow, 0600); err != nil {
		t.Fatal(err)
	}
	const original int64 = 1
	restartFixture(t, f)
	args := directArgs(chTeam, "muse", key, "old stored")
	out, bad := toolCall(t, f, "dot", directDM, args)
	if bad || committedID(t, out, true) != original {
		t.Fatalf("legacy migration: %v", out)
	}
	for _, field := range []string{"to", "text"} {
		change := maps.Clone(args)
		change[field] = "alice"
		if _, bad = toolCall(t, f, "dot", directDM, change); !bad {
			t.Fatalf("accepted %s conflict", field)
		}
	}
	// Reconciliation must not append, rewrite or discard the existing row.
	preserved, err := os.ReadFile(f.sv.store.path)
	if err != nil || !bytes.Equal(preserved, oldRow) || len(f.sv.store.msgs) != 1 {
		t.Fatalf("old operation record changed or duplicated: %s; %v", preserved, err)
	}
	// Different sender may use the same ID. Same text + new ID is a separate DM.
	out, bad = toolCall(t, f, "muse", directDM, directArgs(chTeam, "alice", key, "old stored"))
	if bad || committedID(t, out, false) == original {
		t.Fatalf("sender namespace: %v", out)
	}
	second := directArgs(chTeam, "alice", "operation-shared-002", "old stored")
	out, bad = toolCall(t, f, "dot", directDM, second)
	if bad {
		t.Fatal(out)
	}
	secondID := committedID(t, out, false)
	if secondID == original {
		t.Fatal("different operation deduplicated by text")
	}
	out, bad = toolCall(t, f, "dot", directDM, directArgs(chTeam, "bob", "operation-shared-003", "old stored"))
	if bad || committedID(t, out, false) == secondID {
		t.Fatalf("different recipient: %v", out)
	}
	// Same sender + ID with a different permitted channel is a conflict.
	channelKey := "operation-channel-01"
	out, bad = toolCall(t, f, "alice", directDM, directArgs(chTeam, "bob", channelKey, "hello"))
	if bad {
		t.Fatal(out)
	}
	if _, bad = toolCall(t, f, "alice", directDM, directArgs(chGeneral, "bob", channelKey, "hello")); !bad {
		t.Fatal("channel conflict accepted")
	}
	restartFixture(t, f)
	out, bad = toolCall(t, f, "dot", directDM, second)
	if bad || committedID(t, out, true) != secondID || len(f.sv.store.msgs) != 5 {
		t.Fatalf("restart %v log size %d", out, len(f.sv.store.msgs))
	}
}

func TestDirectDMRetiredToolRemoved(t *testing.T) {
	f := directDMFixture(t)
	for _, member := range []string{"dot", "muse", "alice", "erin"} {
		_, list := mcpCall(t, f, member, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		names := map[string]bool{}
		for _, entry := range list["result"].(map[string]any)["tools"].([]any) {
			name := entry.(map[string]any)["name"].(string)
			names[name] = true
		}
		if !names[directDM] || !names["send"] || !names["inbox"] || names["send_muse_dm"] {
			t.Fatalf("%s: unexpected tool set %v", member, names)
		}
		_, rejected := mcpCall(t, f, member, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_muse_dm","arguments":{"operation_id":"retired-operation-01","text":"no send"}}}`)
		if rejected["error"] == nil || len(f.sv.store.msgs) != 0 {
			t.Fatalf("%s: retired tool accepted or wrote a record: %v", member, rejected)
		}
	}
	// Ordinary replies still use the original send path.
	out, bad := toolCall(t, f, "muse", directDM, directArgs(chTeam, "dot", "ordinary-reply-test", "parent"))
	if bad {
		t.Fatal(out)
	}
	parent := committedID(t, out, false)
	reply, bad := toolCall(t, f, "dot", "send", map[string]any{"channel": chTeam, "to": "muse", "text": "reply", "reply_to": parent})
	if bad || reply["message"].(map[string]any)["reply_to"] != float64(parent) {
		t.Fatalf("ordinary reply broken: %v", reply)
	}
}

func TestDirectDMAuthorization(t *testing.T) {
	f := directDMFixture(t)
	args := directArgs(chTeam, "muse", "operation-auth-0001", "hello")
	for _, change := range []map[string]any{
		{"to": ""}, {"to": "all"}, {"to": "unknown"}, {"to": "viewer"}, {"to": "a2-system"}, {"to": "erin"},
		{"channel": ""}, {"channel": "general"}, {"from": "muse"}, {"reply_to": 1}, {"operation_id": "short"},
	} {
		bad := maps.Clone(args)
		for k, v := range change {
			bad[k] = v
		}
		if _, err := toolCall(t, f, "dot", directDM, bad); !err {
			t.Fatalf("accepted %v", change)
		}
	}
	if _, err := toolCall(t, f, "erin", directDM, directArgs(chTeam, "alice", "operation-auth-0002", "hello")); !err {
		t.Fatal("nonparticipant sent")
	}
	if _, err := toolCall(t, f, "erin", directDM, directArgs(chGeneral, "alice", "operation-auth-0003", "acme deploy")); !err {
		t.Fatal("public lint bypass")
	}
	if code, _ := mcpCall(t, f, "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_dm","arguments":{"channel":"team","to":"muse","operation_id":"operation-auth-0004","text":"hello"}}}`); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated %d", code)
	}
	if len(f.sv.store.msgs) != 0 {
		t.Fatal("rejected calls appended")
	}
}

func TestDirectDMOfflineAndReconnection(t *testing.T) {
	f := directDMFixture(t)
	// Registered recipient with token, previously seen, now disconnected.
	f.sv.live.touch("bob", f.sv.now().Add(-liveWindow-time.Minute))
	args := directArgs(chTeam, "bob", "operation-offline-01", "store while disconnected")
	out, bad := toolCall(t, f, "dot", directDM, args)
	if bad {
		t.Fatal(out)
	}
	id := committedID(t, out, false)
	if away, ok := out["away"].(string); !ok || away == "" {
		t.Fatalf("offline notice missing %v", out)
	}
	if code, states, _ := receiptsAs(t, f, "dot", id); code != 200 || states["bob"] != rcPending {
		t.Fatalf("unexpected delivery %v", states)
	}
	// Restart the core while Bob remains offline. No re-send needed for retrieval.
	restartFixture(t, f)
	got, bad := toolCall(t, f, "bob", "inbox", map[string]any{"channel": chTeam})
	if bad {
		t.Fatal(got)
	}
	rows := got["messages"].([]any)
	if len(rows) != 1 || msgID(t, rows[0].(map[string]any)) != id {
		t.Fatalf("receive %v", got)
	}
	out, bad = toolCall(t, f, "dot", directDM, args)
	if bad || committedID(t, out, true) != id || len(f.sv.store.msgs) != 1 {
		t.Fatalf("replay %v", out)
	}
	if code, states, _ := receiptsAs(t, f, "dot", id); code != 200 || states["bob"] != rcDelivered {
		t.Fatalf("receipt %v", states)
	}
}

func TestDirectDMConcurrentIndependentSenders(t *testing.T) {
	f := directDMFixture(t)
	var wg sync.WaitGroup
	const n = 12
	results := make(chan Message, n*2)
	for _, sender := range []string{"dot", "muse"} {
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(sender string) {
				defer wg.Done()
				out, audit := f.sv.sendDirectDM(sender, chTeam, "alice", "operation-concurrent", "same")
				if audit.err != nil {
					t.Error(audit.err)
					return
				}
				results <- out["message"].(Message)
			}(sender)
		}
	}
	wg.Wait()
	close(results)
	by := map[string]int64{}
	count := 0
	for m := range results {
		if existing := by[m.From]; existing != 0 && existing != m.ID {
			t.Errorf("duplicate %s %d", m.From, m.ID)
		}
		by[m.From] = m.ID
		count++
	}
	if count != n*2 || len(by) != 2 || by["dot"] == by["muse"] || len(f.sv.store.msgs) != 2 {
		t.Fatalf("count=%d IDs=%v stored=%d", count, by, len(f.sv.store.msgs))
	}
}

func TestDirectDMGatewayLostResponseRestart(t *testing.T) {
	py := os.Getenv("AGORA_GATEWAY_TEST_PYTHON")
	if py == "" {
		t.Skip("set AGORA_GATEWAY_TEST_PYTHON")
	}
	f := directDMFixture(t)
	run := func(mode, actor string) map[string]any {
		t.Helper()
		cmd := exec.Command(py, "-B", "integration_new_dm.py")
		cmd.Dir = "../../deploy/access-mcp"
		b, _ := json.Marshal(map[string]any{"url": f.srv.URL, "synthetic_fixture_key": f.tokens[actor], "mode": mode, "actor": actor, "to": "alice"})
		cmd.Stdin = bytes.NewReader(b)
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gateway integration %s: %v %s", mode, err, raw)
		}
		var result map[string]any
		if err = json.Unmarshal(raw, &result); err != nil {
			t.Fatalf("invalid output %s", raw)
		}
		return result
	}
	dropped := run("drop", "dot")
	if dropped["uncertain"] != true || len(f.sv.store.msgs) != 1 {
		t.Fatalf("after drop %v", dropped)
	}
	original := float64(f.sv.store.msgs[0].ID)
	// Access label and token are unchanged; native sender name changes.
	// Reconciliation must recover original ID despite this rename.
	if err := renameMember("dot", "dot-new", "local-cli", time.Now()); err != nil {
		t.Fatal(err)
	}
	restartFixture(t, f)
	got := run("retry", "dot")
	if got["replayed"] != true || got["id"] != original || len(f.sv.store.msgs) != 1 {
		t.Fatalf("retry %v", got)
	}
	other := run("retry", "muse") // same ID, new authenticated sender
	if other["replayed"] != false || other["id"] == original || len(f.sv.store.msgs) != 2 {
		t.Fatalf("sender namespace %v", other)
	}
	if err := renameMember("muse", "muse-new", "local-cli", time.Now()); err != nil {
		t.Fatal(err)
	}
	restartFixture(t, f)
	otherReplay := run("retry", "muse")
	if otherReplay["replayed"] != true || otherReplay["id"] != other["id"] || len(f.sv.store.msgs) != 2 {
		t.Fatalf("renamed Muse retry %v", otherReplay)
	}
	fresh := run("fresh", "dot")
	if fresh["replayed"] != false || fresh["id"] == original || len(f.sv.store.msgs) != 3 {
		t.Fatalf("fresh %v", fresh)
	}
}

func TestDirectDMOperationFollowsMemberRename(t *testing.T) {
	f := directDMFixture(t)
	args := directArgs(chTeam, "bob", "operation-renamed-01", "one identity")
	first, bad := toolCall(t, f, "alice", directDM, args)
	if bad {
		t.Fatal(first)
	}
	id := committedID(t, first, false)
	if err := renameMember("alice", "alice-new", "local-cli", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := renameMember("bob", "bob-new", "local-cli", time.Now()); err != nil {
		t.Fatal(err)
	}
	restartFixture(t, f)
	args["to"] = "bob-new"
	got, bad := toolCall(t, f, "alice", directDM, args)
	if bad || committedID(t, got, true) != id || len(f.sv.store.msgs) != 1 {
		t.Fatalf("renamed sender or recipient did not reconcile: %v", got)
	}
	msg := got["message"].(map[string]any)
	if msg["from"] != "alice-new" || msg["to"] != "bob-new" {
		t.Fatalf("unexpected current names %v", msg)
	}
}
