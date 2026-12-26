package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
)

func dotDMFixture(t *testing.T) *fixture {
	oldChannels, oldMembers := memberChannels, testMembers
	t.Cleanup(func() { memberChannels, testMembers = oldChannels, oldMembers })
	memberChannels = maps.Clone(memberChannels)
	memberChannels["dot"] = []string{chTeam}
	memberChannels["muse"] = []string{chTeam}
	testMembers = append(slices.Clone(testMembers), "muse", "dot")
	return setup(t)
}

func TestDotNewDM(t *testing.T) {
	f := dotDMFixture(t)
	args := map[string]any{"operation_id": "test-operation-0001", "text": "same body"}
	_, list := mcpCall(t, f, "dot", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	found := false
	for _, raw := range list["result"].(map[string]any)["tools"].([]any) {
		if raw.(map[string]any)["name"] == dotDM {
			found = true
		}
	}
	if !found {
		t.Fatal("Dot tool absent")
	}
	_, list = mcpCall(t, f, "muse", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	for _, raw := range list["result"].(map[string]any)["tools"].([]any) {
		if raw.(map[string]any)["name"] == dotDM {
			t.Fatal("Muse tool exposed")
		}
	}
	for _, extra := range []string{"channel", "to", "reply_to", "from"} {
		bad := maps.Clone(args)
		bad[extra] = "other"
		if _, isErr := toolCall(t, f, "dot", dotDM, bad); !isErr {
			t.Fatalf("accepted %s", extra)
		}
	}
	first, err := toolCall(t, f, "dot", dotDM, args)
	if err || first["replayed"] != false {
		t.Fatalf("first %v", first)
	}
	mid := first["message"].(map[string]any)["id"]
	second, err := toolCall(t, f, "dot", dotDM, args)
	if err || second["replayed"] != true || second["message"].(map[string]any)["id"] != mid {
		t.Fatalf("retry %v", second)
	}
	bad := maps.Clone(args)
	bad["text"] = "different"
	if _, err := toolCall(t, f, "dot", dotDM, bad); !err {
		t.Fatal("different body accepted")
	}
	distinct := maps.Clone(args)
	distinct["operation_id"] = "test-operation-0002"
	third, err := toolCall(t, f, "dot", dotDM, distinct)
	if err || third["message"].(map[string]any)["id"] == mid {
		t.Fatalf("distinct operation %v", third)
	}
	// Existing common send/inbox behavior remains independent.
	if _, err := toolCall(t, f, "muse", "send", map[string]any{"channel": "team", "to": "dot", "text": "reply", "reply_to": mid}); err {
		t.Fatal("ordinary reply failed")
	}
	restartFixture(t, f)
	got, err := toolCall(t, f, "dot", dotDM, args)
	if err || got["replayed"] != true || got["message"].(map[string]any)["id"] != mid {
		t.Fatalf("restart %v", got)
	}
	if len(f.sv.store.msgs) != 3 {
		t.Fatalf("stored %d", len(f.sv.store.msgs))
	}
}

func TestDotNewDMConcurrent(t *testing.T) {
	f := dotDMFixture(t)
	var wg sync.WaitGroup
	results := make(chan int64, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, audit := f.sv.sendDotDM("dot", "concurrent-op-0001", "one")
			if audit.err != nil {
				t.Error(audit.err)
				return
			}
			results <- out["message"].(Message).ID
		}()
	}
	wg.Wait()
	close(results)
	n := 0
	for id := range results {
		if id != 1 {
			t.Errorf("ID %d", id)
		}
		n++
	}
	if n != 20 || len(f.sv.store.msgs) != 1 {
		t.Fatalf("results=%d stored=%d", n, len(f.sv.store.msgs))
	}
}

func TestDotNewDMGatewayLostResponseRestart(t *testing.T) {
	py := os.Getenv("AGORA_GATEWAY_TEST_PYTHON")
	if py == "" {
		t.Skip("set AGORA_GATEWAY_TEST_PYTHON")
	}
	f := dotDMFixture(t)
	run := func(mode string) map[string]any {
		t.Helper()
		cmd := exec.Command(py, "-B", "integration_new_dm.py")
		cmd.Dir = "../../deploy/access-mcp"
		b, _ := json.Marshal(map[string]any{"url": f.srv.URL, "synthetic_fixture_key": f.tokens["dot"], "mode": mode})
		cmd.Stdin = bytes.NewReader(b)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gateway integration %s: %v %s", mode, err, out)
		}
		var result map[string]any
		if err = json.Unmarshal(out, &result); err != nil {
			t.Fatalf("invalid output %s", out)
		}
		return result
	}
	dropped := run("drop")
	if dropped["uncertain"] != true || len(f.sv.store.msgs) != 1 {
		t.Fatalf("after dropped response: %v", dropped)
	}
	original := f.sv.store.msgs[0].ID
	// First process and its gateway memory no longer exist; reopen the core log.
	restartFixture(t, f)
	retry := run("retry")
	if retry["replayed"] != true || retry["id"] != float64(original) || len(f.sv.store.msgs) != 1 {
		t.Fatalf("restart retry %v", retry)
	}
	fresh := run("fresh")
	if fresh["replayed"] != false || fresh["id"] == float64(original) || len(f.sv.store.msgs) != 2 {
		t.Fatalf("new operation %v", fresh)
	}
}
