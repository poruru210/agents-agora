package main

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"
)

func TestMuseDMIDsNoSideEffects(t *testing.T) {
	oldChannels, oldMembers := memberChannels, testMembers
	t.Cleanup(func() { memberChannels, testMembers = oldChannels, oldMembers })
	memberChannels = maps.Clone(memberChannels)
	memberChannels["muse"] = []string{chTeam}
	memberChannels["dot"] = []string{chTeam}
	testMembers = append(slices.Clone(testMembers), "muse", "dot")
	f := setup(t)
	write := func(c, from, to string) int64 {
		m, e := f.sv.store.append(c, from, to, "synthetic body must never appear", "", time.Now())
		if e != nil {
			t.Fatal(e)
		}
		return m.ID
	}
	a := write(chTeam, "muse", "dot")
	write(chTeam, "muse", "all")
	write(chTeam, "muse", "alice")
	b := write(chTeam, "muse", "dot")
	write(chGeneral, "muse", "dot")
	write(chTeam, "alice", "dot")
	c := write(chTeam, "muse", "dot")
	rpc := func(who, m string, p any) map[string]any {
		_, o := f.req(t, "POST", "/mcp", f.tokens[who], map[string]any{"jsonrpc": "2.0", "id": 1, "method": m, "params": p})
		return o
	}
	page := func(who string, args map[string]any) map[string]any {
		return rpc(who, "tools/call", map[string]any{"name": museIDs, "arguments": args})
	}
	expected := func(s int64, l int, ids []int64, next int64, more bool) {
		out := page("dot", map[string]any{"since": s, "limit": l})
		result, ok := out["result"].(map[string]any)
		if !ok || result["isError"] != false {
			t.Fatal(out)
		}
		p := result["structuredContent"].(map[string]any)
		if len(p) != 3 || p["more"] != more || p["next_since"] != float64(next) {
			t.Fatal(p)
		}
		rows := p["message_ids"].([]any)
		if len(rows) != len(ids) {
			t.Fatal(p)
		}
		for i, v := range ids {
			if rows[i] != float64(v) {
				t.Fatal(rows)
			}
		}
	}
	expected(0, 2, []int64{a, b}, b, true)
	expected(b, 2, []int64{c}, c, false)
	expected(c, 2, nil, c, false)
	expected(0, 3, []int64{a, b, c}, c, false)
	// Simulated failure after the first page: replaying the previous confirmed cursor is stable.
	expected(0, 2, []int64{a, b}, b, true)
	for _, id := range []int64{a, b, c} {
		status, st, _ := receiptsAs(t, f, "muse", id)
		if status != 200 || st["dot"] != rcPending {
			t.Fatalf("ID lookup changed delivery: %v", st)
		}
	}
	if page("muse", map[string]any{"since": 0, "limit": 1})["error"] == nil {
		t.Fatal("other member exposed")
	}
	for _, bad := range []map[string]any{{"since": 0, "limit": 51}, {"since": -1, "limit": 1}, {"since": 0}, {"since": 0, "limit": 1, "to": "alice"}} {
		res := page("dot", bad)["result"].(map[string]any)
		if res["isError"] != true {
			t.Fatal(res)
		}
	}
	for _, who := range []string{"dot", "muse", "alice"} {
		res := rpc(who, "tools/list", map[string]any{})["result"].(map[string]any)
		shown := false
		for _, row := range res["tools"].([]any) {
			if row.(map[string]any)["name"] == museIDs {
				shown = true
			}
		}
		if shown != (who == "dot") {
			t.Fatal(fmt.Sprintf("scope: %s", who))
		}
	}
}
