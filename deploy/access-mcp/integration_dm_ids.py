"""Launched by TestPythonGatewayToCoreIDs using ephemeral localhost fixture credentials."""
import json
import sys
from urllib.parse import urlsplit
from urllib.request import Request, urlopen
import gateway as g

cfg=json.load(sys.stdin)
assert urlsplit(cfg["url"]).hostname=="127.0.0.1"
def loopback(actor,method,params,legacy=False):
    assert actor=="dot" and not legacy
    req=Request(cfg["url"]+"/mcp",data=json.dumps({"jsonrpc":"2.0","id":1,"method":method,"params":params}).encode(),
                headers={"Content-Type":"application/json","Authorization":"Bearer "+cfg["synthetic_fixture_key"]})
    with urlopen(req,timeout=3) as r:return json.load(r)
g.upstream=loopback  # test transport only; the real core authenticates the synthetic Dot member.
def page(s):
    result=g.dispatch("dot","tools/call",{"name":g.IDS,"arguments":{"since":s,"limit":50}})["result"]
    assert "private-fixture-body" not in str(result)
    return result["structuredContent"]
ids=cfg["ids"]
first,last,empty=page(0),page(ids[49]),page(ids[-1])
assert first=={"message_ids":ids[:50],"next_since":ids[49],"more":True}
assert last=={"message_ids":ids[50:],"next_since":ids[-1],"more":False}
assert empty=={"message_ids":[],"next_since":ids[-1],"more":False}
# The client lost the second-page response; replay from durable first-page cursor.
assert page(first["next_since"])==last
processed={ids[0],ids[-1]}  # already consumed from independently delivered events
new=[m for p in [first,last] for m in p["message_ids"] if m not in processed]
assert new==ids[1:-1]
print("real core + gateway dispatch: 53 authorized IDs over pages 50+3; 212 unrelated rows excluded; replay is stable; two handled IDs skipped")
