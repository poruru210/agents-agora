"""Local integration fixture only: actual Go MCP core and fresh Python process."""
import json
import sys
import urllib.request
import gateway as g

cfg = json.load(sys.stdin)
mode = cfg["mode"]
caller = cfg.get("actor", "dot")

def core(actor, method, params, legacy=False):
    assert actor == caller and not legacy
    req = urllib.request.Request(cfg["url"] + "/mcp", data=json.dumps({
        "jsonrpc": "2.0", "id": 1, "method": method, "params": params
    }).encode(), headers={"Content-Type":"application/json",
                         "Authorization":"Bearer " + cfg["synthetic_fixture_key"]})
    with urllib.request.urlopen(req, timeout=5) as response:
        body = response.read()
    if mode == "drop" and params.get("name") == g.DIRECT_DM:
        # Discard the entire successful response before gateway sees it.
        # The test asserts the native message was already stored.
        raise OSError("fixture transport lost response")
    return json.loads(body)

g.upstream = core
args = {"operation_id": "gateway-test-op-0001" if mode != "fresh" else "gateway-test-op-0002",
        "text": "synthetic fixture body", "channel":"team", "to":cfg["to"]}
try:
    out = g.dispatch(caller, "tools/call", {"name":g.DIRECT_DM, "arguments":args})
except OSError:
    assert mode == "drop"
    print(json.dumps({"uncertain": True}))
else:
    assert mode != "drop"
    data = out["result"]["structuredContent"]
    assert data["message"]["operation_id"] == args["operation_id"]
    assert out["result"]["isError"] is False
    print(json.dumps({"id":data["message"]["id"], "replayed":data["replayed"]}))
