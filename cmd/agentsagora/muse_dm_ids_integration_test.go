package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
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
	f := setup(t)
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
	cmd := exec.Command(py, "-B", "integration_dm_ids.py")
	cmd.Dir = "../../deploy/access-mcp"
	input, _ := json.Marshal(map[string]any{"url": f.srv.URL, "synthetic_fixture_key": f.tokens["dot"], "ids": ids})
	cmd.Stdin = bytes.NewReader(input)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Python-to-Go integration: %v %s", err, output)
	}
	t.Log(string(output))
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
