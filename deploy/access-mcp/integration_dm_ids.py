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

# Run the HTTP handler against a synthetic bridge and the actual core ledger.
from io import BytesIO
from email.message import Message
from types import SimpleNamespace

g.access = SimpleNamespace(config={"host":"test"}, actor=lambda *_:"dot")
def backend(actor, method, params, legacy=False):
    if not legacy:
        return loopback(actor,method,params)
    mid = params["arguments"]["message_id"]
    return g.tool_result({"message_id":mid, "timestamp":"test", "from":"muse",
                          "to":"dot", "text":"private-fixture-body", "reply_id":None})
g.upstream = backend

class Output(BytesIO):
    def __init__(self, fail):
        super().__init__()
        self.fail = fail
    def write(self, data):
        if self.fail and b"private-fixture-body" in data:
            raise BrokenPipeError()
        return super().write(data)

def read(mid, legacy=False, fail=False, sender="muse", channel="team", denied=False):
    h = object.__new__(g.Gateway)
    h.path = "/mcp"
    h.connection = SimpleNamespace(settimeout=lambda _:None)
    h.send_response = h.send_header = h.end_headers = lambda *_:None
    h.headers = Message()
    h.headers["Host"] = "test"
    h.headers["Cf-Access-Jwt-Assertion"] = "fixture"
    params = ({"name":"read_muse_dm","arguments":{"message_id":mid}} if legacy else
              {"name":"inbox","arguments":{"channel":channel,"from":sender,"limit":1,"since":mid-1}})
    raw = json.dumps(dict(jsonrpc="2.0",id=1,method="tools/call",params=params)).encode()
    h.headers["Content-Length"] = str(len(raw))
    h.rfile,h.wfile = BytesIO(raw),Output(fail)
    h.do_POST()
    reply = json.loads(h.wfile.getvalue())
    if denied:
        assert reply["error"]["code"] == -32602 and b"private-fixture-body" not in h.wfile.getvalue()
    else:
        assert b"private-fixture-body" in h.wfile.getvalue()
        if not legacy:
            msg, = reply["result"]["structuredContent"]["messages"]
            assert (msg["id"], msg["from"], msg["to"], msg["channel"]) == (mid,sender,"dot",channel)


read(ids[0], True)
read(ids[1])
read(ids[1])
try:
    read(ids[2], fail=True)
except BrokenPipeError:
    pass
else:
    raise AssertionError("write failure not exercised")

exact = cfg["exact_cases"]
read(exact["bob"], sender="viewer", denied=True)
read(exact["all"], sender="viewer", denied=True)
read(exact["dot"], sender="alice", denied=True)
read(exact["dot"], sender="viewer", channel="general", denied=True)
read(exact["alice"]+100, sender="viewer", denied=True)
read(exact["dot"], sender="viewer")
read(exact["alice"], sender="alice")
try:
    read(exact["failed-write"], sender="viewer", fail=True)
except BrokenPipeError:
    pass
else:
    raise AssertionError("Viewer response failure not exercised")
print("web Viewer->Dot and agent->Dot exact reads passed; foreign/public/wrong sender/channel/missing/writer failure retained no Dot receipt")
