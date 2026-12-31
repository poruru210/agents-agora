import json
import time
import unittest
from types import SimpleNamespace
from unittest.mock import patch, Mock

from cryptography.hazmat.primitives.asymmetric import rsa
import jwt
import gateway as g


class Policies(unittest.TestCase):
    def setUp(self):
        self.cfg = dict(issuer="https://id.example.org", host="demo.example.org",
                        owner="owner@example.org", client_id="test.access", audience="example")
        self.access = g.Access(self.cfg)
        self.key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        self.access.keys = Mock()
        self.access.keys.get_signing_key_from_jwt.return_value = SimpleNamespace(key=self.key.public_key())

    def sign(self, **overrides):
        claims = dict(iss=self.cfg["issuer"], aud=["example"], sub="owner",
                      email=self.cfg["owner"], type="app", exp=int(time.time())+60, iat=int(time.time()))
        claims.update(overrides)
        return jwt.encode(claims, self.key, algorithm="RS256")

    def test_owner(self):
        self.assertEqual(self.access.actor(self.sign(), ""), "dot")
        for change in (dict(email="other@example.org"), dict(aud=["viewer"]),
                       dict(iss="https://other.example.org"), dict(exp=1), dict(type="org"),
                       dict(sub=""), dict(common_name="test.access")):
            with self.assertRaises((PermissionError, jwt.PyJWTError)):
                self.access.actor(self.sign(**change), "")
        self.access.keys.get_signing_key_from_jwt.return_value.key = rsa.generate_private_key(
            public_exponent=65537, key_size=2048).public_key()
        with self.assertRaises(jwt.InvalidSignatureError):
            self.access.actor(self.sign(), "")

    @patch.object(g, "token", return_value="synthetic")
    def test_service(self, _):
        assertion = self.sign(sub="", email=None, common_name="test.access")
        self.assertEqual(self.access.actor(assertion, "Bearer synthetic"), "muse")
        for auth in ("", "Bearer wrong"):
            with self.assertRaises(PermissionError):
                self.access.actor(assertion, auth)
        with self.assertRaises(PermissionError):
            self.access.actor(self.sign(sub="", email=None, common_name="other.access"), "Bearer synthetic")

    @patch.object(g, "upstream")
    def test_separation(self, backend):
        for method in ["events/list", "events/subscribe", "events/unsubscribe"]:
            self.assertEqual(g.dispatch("muse", method, {})["error"]["code"], -32601)
        for who, name in [("dot", "put_file"), ("muse", "get_file"), ("muse", "reply_muse_dm")]:
            with self.assertRaises(PermissionError):
                g.dispatch(who, "tools/call", {"name": name})
        for name,args in [("inbox", {"channel":"team"}), ("send", {"channel":"team","to":"all"}),
                          ("send", {"channel":"team","to":"muse","text":"new"})]:
            with self.assertRaises(ValueError):
                g.dispatch("dot","tools/call",{"name":name,"arguments":args})
        with self.assertRaises(ValueError):
            g.dispatch("dot","events/subscribe",{"name":g.DM,"arguments":{"to":"other"}})
        backend.assert_not_called()

    @patch.object(g, "upstream")
    def test_retired_dm_removed(self, backend):
        args = {"operation_id":"gateway-retired-op1", "text":"no send"}
        for actor in ("dot", "muse", "viewer"):
            with self.assertRaises(PermissionError):
                g.dispatch(actor, "tools/call", {"name":"send_muse_dm","arguments":args})
        backend.assert_not_called()

    @patch.object(g, "upstream")
    def test_general_dm_operation(self, backend):
        args = {"operation_id":"gateway-general-op1", "text":"fixture", "channel":"team", "to":"alice"}
        for actor in ("dot", "muse"):
            for extra in ("from", "reply_to"):
                with self.assertRaises(ValueError):
                    g.dispatch(actor, "tools/call", {"name":g.DIRECT_DM, "arguments":dict(args, **{extra:"other"})})
            for change in ({"to": "all"}, {"to": ""}, {"channel": ""}):
                with self.assertRaises(ValueError):
                    g.dispatch(actor, "tools/call", {"name":g.DIRECT_DM, "arguments":dict(args, **change)})
        with self.assertRaises(PermissionError):
            g.dispatch("viewer", "tools/call", {"name":g.DIRECT_DM, "arguments":args})
        backend.assert_not_called()
        for actor in ("dot", "muse"):
            message = dict(id=42, **{"from":actor}, **args)
            identity = g.tool_result({"you": actor})
            backend.side_effect = [identity, g.tool_result({"message":message, "replayed":False, "away":"alice away"})]
            out = g.dispatch(actor, "tools/call", {"name":g.DIRECT_DM, "arguments":args})
            backend.assert_called_with(actor, "tools/call", {"name":g.DIRECT_DM, "arguments":args})
            self.assertEqual(out["result"]["structuredContent"]["away"],"alice away")
            for field,value in (("from","viewer"),("to","bob"),("channel","general"),("operation_id","different"),("reply_to",1)):
                backend.side_effect = [identity, g.tool_result({"message":dict(message, **{field:value}), "replayed":False})]
                with self.assertRaises(OSError):
                    g.dispatch(actor, "tools/call", {"name":g.DIRECT_DM,"arguments":args})

    @patch.object(g, "upstream")
    def test_direct_dm_native_rename(self, backend):
        args = {"operation_id":"gateway-renamed-op1","text":"fixture","channel":"team","to":"alice"}
        row = dict(id=42, **{"from":"muse-renamed"}, **args)
        identity = g.tool_result({"you":"muse-renamed"})
        backend.side_effect = [identity,g.tool_result({"message":row,"replayed":True})]
        out = g.dispatch("muse", "tools/call", {"name":g.DIRECT_DM,"arguments":args})
        self.assertEqual(out["result"]["structuredContent"]["message"]["from"],"muse-renamed")
        self.assertEqual(backend.call_args_list[0].args,("muse","tools/call",{"name":"members","arguments":{}}))
        self.assertEqual(backend.call_args_list[1].args,("muse","tools/call",{"name":g.DIRECT_DM,"arguments":args}))
        backend.side_effect = [identity,g.tool_result({"message":dict(row, **{"from":"muse"}),"replayed":True})]
        with self.assertRaises(OSError):
            g.dispatch("muse","tools/call",{"name":g.DIRECT_DM,"arguments":args})
        backend.reset_mock()
        backend.side_effect = [g.rpc_error(-32603,"missing native identity")]
        with self.assertRaises(OSError):
            g.dispatch("muse","tools/call",{"name":g.DIRECT_DM,"arguments":args})
        backend.assert_called_once_with("muse","tools/call",{"name":"members","arguments":{}})

    @patch.object(g, "upstream")
    def test_dot_discovery_shared_channels(self, backend):
        backend.return_value = g.tool_result({"you":"dot", "your_channels":["team"], "members":[
            {"name":"dot","channels":["team"]},
            {"name":"muse","channels":["team"]},
            {"name":"alice","channels":["team","general"]},
            {"name":"bob","channels":["general"]},
        ]})
        out = g.dispatch("dot","tools/call",{"name":"members","arguments":{}})
        self.assertEqual(out["result"]["structuredContent"]["members"],
                         [{"name":"dot","channels":["team"]},{"name":"muse","channels":["team"]},{"name":"alice","channels":["team"]}])

    @patch.object(g, "upstream")
    def test_generic_tool_discovery(self, backend):
        generic = {"name":g.DIRECT_DM,"inputSchema":{"properties":{},"required":["channel","to","operation_id","text"]}}
        # Even a mixed-version native core/legacy bridge advertising the
        # retired name must not expose it or forward calls through the gateway.
        retired = {"name":"send_muse_dm","inputSchema":{"properties":{}}}
        native = {"result":{"tools":[generic,retired]}}
        legacy = {"result":{"tools":[retired]}}
        backend.side_effect = [native,legacy,native]
        self.assertEqual(g.tools_for("dot")["result"]["tools"],[generic])
        self.assertEqual(g.tools_for("muse")["result"]["tools"],[generic])
        backend.side_effect = [legacy,legacy,legacy]
        self.assertEqual(g.tools_for("dot")["result"]["tools"],[])
        self.assertEqual(g.tools_for("muse")["result"]["tools"],[])

    @patch.object(g, "upstream")
    def test_compatibility(self, backend):
        for filters in ({}, {"channel":"team"}, {"from":"viewer"}):
            req={"name":g.DM,"arguments":filters}
            g.dispatch("dot","events/subscribe",req)
            backend.assert_called_with("dot","events/subscribe",req)
        old={"name":"agora.dot_dm_received","arguments":{}}
        g.dispatch("dot","events/subscribe",old)
        backend.assert_called_with("dot","events/subscribe",old,True)
        new={"name":g.DM,"arguments":{"channel":"team","from":"muse"}}
        g.dispatch("dot","events/subscribe",new)
        backend.assert_called_with("dot","events/subscribe",new)
        backend.return_value={"result":{"content":[{"text":json.dumps({"message_id":42,"timestamp":"test"})}]}}
        r=g.dot_call("inbox",{"channel":"team","since":41,"from":"muse","limit":1})
        self.assertEqual(r["result"]["structuredContent"]["messages"][0]["id"],42)
        backend.assert_called_with("dot","tools/call",{"name":"read_muse_dm","arguments":{"message_id":42}},True)
        backend.return_value = g.tool_result({"reply_id":43,"thread_id":42})
        reply = g.dispatch("dot","tools/call",{"name":"send","arguments":{"channel":"team","to":"muse","reply_to":42,"text":"reply"}})
        self.assertEqual(reply["result"]["structuredContent"]["message"]["id"],43)
        backend.assert_called_with("dot","tools/call",{"name":"reply_muse_dm","arguments":{"message_id":42,"text":"reply"}},True)
        g.dispatch("dot","tools/call",{"name":"reply_muse_dm","arguments":{"message_id":42,"text":"reply"}})
        backend.assert_called_with("dot","tools/call",{"name":"reply_muse_dm","arguments":{"message_id":42,"text":"reply"}},True)


    @patch.object(g, "upstream")
    def test_exact_direct_message(self, backend):
        args = {"channel":"team", "from":"viewer", "since":41, "limit":1}
        row = {"id":42, "channel":"team", "from":"viewer", "to":"dot"}
        identity = g.tool_result({"you":"dot"})
        def response(msg):
            return g.tool_result({"messages":[msg], "next_since":42, "more":False})
        for change in [{"to":"all"}, {"to":"muse"}, {"from":"muse"}, {"channel":"general"}, {"id":43}]:
            backend.side_effect = [identity, response(dict(row, **change))]
            with self.assertRaises(PermissionError):
                g.dot_call("inbox", args)
        for change in [{"channel":"general"},{"limit":True},{"since":True},{"sent":True},{"from":""}]:
            backend.reset_mock()
            with self.assertRaises(ValueError):
                g.dot_call("inbox",dict(args, **change))
            backend.assert_not_called()
        backend.side_effect = [identity, response(row)]
        self.assertEqual(g.dot_call("inbox",args)["result"]["structuredContent"]["messages"], [row])
        backend.assert_called_with("dot","tools/call",{"name":"inbox","arguments":dict(args,exact_dm="peek")})
        backend.side_effect = [identity, g.rpc_error(-32602, "old core")]
        with self.assertRaises(PermissionError):
            g.dot_call("inbox",args)

    @patch.object(g, "relay")
    def test_websocket(self, relay):
        import base64
        import http.client
        import threading
        async def accept(client, path, key, authorization):
            client.sendall(b"HTTP/1.1 101 Switching Protocols\r\n\r\n")
        relay.side_effect = accept
        headers = {"Host": self.cfg["host"], "Upgrade": "websocket", "Connection":"Upgrade",
                   "Sec-WebSocket-Version":"13", "Authorization":"Bearer synthetic",
                   "Sec-WebSocket-Key":base64.b64encode(bytes(16)).decode(),
                   "Cf-Access-Jwt-Assertion":self.sign(sub="",email=None,common_name=self.cfg["client_id"])}
        with patch.object(g, "access", self.access, create=True), patch.object(g, "token", return_value="synthetic"), \
                g.ThreadingHTTPServer(("127.0.0.1",0),g.Gateway) as server:
            threading.Thread(target=server.serve_forever,daemon=True).start()
            try:
                for path,extra,status in [
                    ("/ws",{"Authorization":"Bearer wrong"},403),
                    ("/ws",{"Cf-Access-Jwt-Assertion":self.sign()},403),
                    ("/ws",{"Origin":"https://example.org"},403),
                    ("/ws?token=bad",{},403), ("/ws?channel=team",{},101)]:
                    c = http.client.HTTPConnection(*server.server_address,timeout=3)
                    try:
                        c.request("GET",path,headers=headers | extra)
                        self.assertEqual(c.getresponse().status,status)
                    finally:
                        c.close()
                relay.assert_awaited_once()
            finally:
                server.shutdown()


    @patch.object(g, "upstream")
    def test_no_receipt_for_mismatch_or_later_dm(self, backend):
        params = {"name":"read_muse_dm", "arguments":{"message_id":42}}
        row = {"message_id":43, "from":"muse", "to":"dot", "text":"fixture"}
        with self.assertRaises(ValueError):
            g.record_bridge_read("dot","tools/call",params,g.tool_result(row))
        backend.assert_not_called()
        row["message_id"] = 42
        backend.return_value = g.tool_result({"message_ids":[43], "next_since":43, "more":False})
        with self.assertRaises(ValueError):
            g.record_bridge_read("dot","tools/call",params,g.tool_result(row))
        backend.assert_called_once_with("dot","tools/call",{"name":g.IDS,"arguments":{"since":41,"limit":1}})


if __name__ == "__main__":
    unittest.main()
