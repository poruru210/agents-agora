package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"
)

func TestPythonGatewayToCoreIDs(t *testing.T) {
	py := os.Getenv("AGORA_GATEWAY_TEST_PYTHON")
	if py == "" {
		t.Skip("set AGORA_GATEWAY_TEST_PYTHON to a Python with PyJWT")
	}
	oldChannels, oldMembers := memberChannels, testMembers
	t.Cleanup(func() { memberChannels, testMembers = oldChannels, oldMembers })
	memberChannels = maps.Clone(memberChannels)
	memberChannels["muse"] = []string{chTeam}
	memberChannels["dot"] = []string{chTeam}
	testMembers = append(slices.Clone(testMembers), "muse", "dot")
	v := setupView(t)
	f := v.fixture
	ids := []int64{}
	for i := 0; i < 53; i++ {
		for _, m := range [][3]string{{chTeam, "muse", "all"}, {chTeam, "muse", "alice"}, {chTeam, "alice", "dot"}, {chGeneral, "muse", "dot"}, {chTeam, "muse", "dot"}} {
			row, e := f.sv.store.append(m[0], m[1], m[2], "private-fixture-body", "", time.Now())
			if e != nil {
				t.Fatal(e)
			}
			if m == [3]string{chTeam, "muse", "dot"} {
				ids = append(ids, row.ID)
			}
		}
	}
	// Enter through the actual viewer form, not through a made-up member named viewer.
	_, cookie := v.login(t, v.viewerTok, "")
	vt := v.csrf(t, cookie)
	vi := map[string]int64{}
	for _, to := range []string{"bob", "all", "dot", "dot"} {
		status, out := v.viewSend(t, cookie, v.origin, url.Values{"csrf": {vt}, "channel": {chTeam}, "to": {to}, "text": {"private-fixture-body"}})
		if status != 200 || out["from"] != viewerName {
			t.Fatal(status, out)
		}
		key := to
		if _, ok := vi[key]; ok {
			key = "failed-write"
		}
		vi[key] = msgID(t, out)
	}
	status, out := send(t, f, "alice", chTeam, "dot", "private-fixture-body")
	if status != 200 {
		t.Fatal(status, out)
	}
	vi["alice"] = msgID(t, out)
	for _, actor := range []string{"alice", "muse"} {
		_, denied := toolCall(t, f, actor, "inbox", map[string]any{"channel": chTeam, "from": viewerName, "since": vi["dot"] - 1, "limit": 1, "exact_dm": "deliver"})
		if !denied {
			t.Fatal("native exact lookup allowed wrong actor", actor)
		}
	}
	// Before this change, the gateway used this paged member filter for viewer.
	// Viewer is not an agent member, and the general filter must remain restricted.
	if _, denied := toolCall(t, f, "dot", "inbox", map[string]any{"channel": chTeam, "from": viewerName, "since": vi["dot"] - 1, "limit": 1}); !denied {
		t.Fatal("ordinary general viewer filter expanded")
	}
	cmd := exec.Command(py, "-B", "integration_dm_ids.py")
	cmd.Dir = "../../deploy/access-mcp"
	input, _ := json.Marshal(map[string]any{"url": f.srv.URL, "synthetic_fixture_key": f.tokens["dot"], "ids": ids, "exact_cases": vi})
	cmd.Stdin = bytes.NewReader(input)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Python-to-Go integration: %v %s", err, output)
	}
	t.Log(string(output))
	for key, id := range vi {
		got, _ := f.sv.deliv.of(id)
		_, delivered := got["dot"]
		if delivered != (key == "dot" || key == "alice") {
			t.Fatalf("delivery changed for %s", key)
		}
	}
	for _, id := range ids {
		_, st, _ := receiptsAs(t, f, "muse", id)
		want := rcPending
		if id == ids[0] || id == ids[1] {
			want = rcDelivered
		}
		if st["dot"] != want {
			t.Fatal(fmt.Sprintf("receipt changed %d", id))
		}
	}
}
