"""Authenticated loopback adapter for a two-member Agora deployment."""
import asyncio
import base64
from urllib.parse import parse_qsl, urlencode
import hmac
import http.client
import json
import logging
import re
import ssl
from contextvars import ContextVar
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import jwt

current_assertion = ContextVar("assertion")
CONFIG = Path.home() / ".config" / "agentsagora"
LEGACY = {"check_agora_connection", "read_agora_test_post", "reply_agora_test_post",
          "read_muse_dm", "reply_muse_dm"}
DM = "agora.dm.received"
OLD_EVENTS = {"agora.dot_dm_received", "agora.dot_test_posted"}
CHAT = {"members", "inbox", "send"}


class Access:
    def __init__(self, config):
        self.config = config
        self.keys = jwt.PyJWKClient(config["issuer"] + "/cdn-cgi/access/certs", timeout=5)

    def actor(self, assertion, authorization):
        key = self.keys.get_signing_key_from_jwt(assertion).key
        c = jwt.decode(assertion, key, algorithms=["RS256"], issuer=self.config["issuer"],
                       audience=self.config["audience"], options={"require": ["exp", "iat", "sub"]})
        if c.get("type") != "app":
            raise PermissionError
        if c["sub"] and c.get("email") == self.config["owner"] and not c.get("common_name"):
            return "dot"
        if c["sub"] == "" and c.get("common_name") == self.config["client_id"] and not c.get("email"):
            if hmac.compare_digest(authorization, "Bearer " + token("muse")):
                return "muse"
        raise PermissionError


def token(actor):
    filename = {"dot": "dot-bridge.token", "muse": "muse-agent.token"}[actor]
    value = (CONFIG / filename).read_text().strip()
    if not value:
        raise PermissionError
    return value


def upstream(actor, method, params, legacy=False):
    headers = {"Content-Type": "application/json"}
    if legacy:
        if actor != "dot":
            raise PermissionError
        conn = http.client.HTTPConnection("127.0.0.1", 18768, timeout=20)
        headers.update({"Host": access.config["host"], "Cf-Access-Jwt-Assertion": current_assertion.get()})
    else:
        conn = http.client.HTTPSConnection("127.0.0.1", 18765, context=tls, timeout=20)
        headers["Authorization"] = "Bearer " + token(actor)
    try:
        body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
        conn.request("POST", "/mcp", body, headers)
        resp = conn.getresponse()
        if resp.status != 200:
            raise OSError("upstream unavailable")
        return json.loads(resp.read(8 << 20))
    finally:
        conn.close()


def rpc_error(code, message):
    return {"error": {"code": code, "message": message}}


def tool_result(data):
    return {"result": {"structuredContent": data, "isError": False,
                       "content": [{"type": "text", "text": json.dumps(data, ensure_ascii=False)}]}}


IDS = "list_muse_dm_ids"
NEW_DM = "send_muse_dm"  # legacy compatibility only
DIRECT_DM = "send_dm"

def dm_id_page(args):
    if (set(args) != {"since", "limit"} or type(args["since"]) is not int or
            not 0 <= args["since"] < (1 << 63) or type(args["limit"]) is not int or
            not 1 <= args["limit"] <= 50):
        raise ValueError("invalid page")
    r = upstream("dot", "tools/call", {"name": IDS, "arguments": args})
    res = r.get("result", {})
    if "error" in r or res.get("isError") is not False:
        raise OSError("DM ID page unavailable")
    page = res.get("structuredContent", {})
    ids = page.get("message_ids")
    more = page.get("more")
    last = args["since"]
    if (not isinstance(ids, list) or len(ids) > args["limit"] or type(more) is not bool
            or (more and len(ids) != args["limit"])):
        raise OSError("invalid DM ID page")
    for mid in ids:
        if type(mid) is not int or not last < mid < (1 << 63):
            raise OSError("invalid DM ID page")
        last = mid
    if type(page.get("next_since")) is not int or page["next_since"] != last:
        raise OSError("invalid DM ID cursor")
    return tool_result({"message_ids": ids, "next_since": last, "more": more})


def record_bridge_read(actor, method, params, out):
    """Only after a completed response, reuse the core's inbox receipt writer."""
    if actor != "dot" or method != "tools/call":
        return
    args = params.get("arguments", {})
    result = out.get("result", {})
    if not isinstance(args, dict) or result.get("isError") or not result.get("content"):
        return
    if params.get("name") == "read_muse_dm":
        mid = args.get("message_id")
        row = json.loads(result["content"][0]["text"])
    elif params.get("name") == "inbox" and (args.get("channel"), args.get("from")) == ("team", "muse"):
        mid = args["since"] + 1
        row = result["structuredContent"]["messages"][0]
    else:
        return
    if (type(mid) is not int or mid <= 0 or row.get("message_id") != mid
            or row.get("from") != "muse" or row.get("to") != "dot"
            or not isinstance(row.get("text"), str)):
        raise ValueError("unexpected bridge row")
    # Verify the exact ID before inbox can mark a later message delivered.
    # The log is append-only, so this row remains first after mid-1.
    page = dm_id_page({"since": mid - 1, "limit": 1})["result"]["structuredContent"]
    if page["message_ids"] != [mid]:
        raise ValueError("missing DM")
    r = upstream("dot", "tools/call", {"name": "inbox", "arguments": {
        "channel": "team", "from": "muse", "since": mid - 1, "limit": 1}})
    msg = r["result"]["structuredContent"]["messages"][0]
    if (msg["id"], msg["channel"], msg["from"], msg["to"]) != (mid, "team", "muse", "dot"):
        raise ValueError("unexpected receipt target")


def new_dot_dm(args):
    # The native core commits the operation ID atomically in the message log.
    # No independent gateway ledger, fallback raw send, or automatic resend.
    if (set(args) != {"operation_id", "text"} or
            not isinstance(args["operation_id"], str) or
            not re.fullmatch(r"[A-Za-z0-9_-]{16,128}", args["operation_id"]) or
            not isinstance(args["text"], str) or not args["text"].strip() or
            len(args["text"].encode("utf-8")) > 16384):
        raise ValueError("invalid new DM")
    r = upstream("dot", "tools/call", {"name": NEW_DM, "arguments": args})
    if "error" in r or r.get("result", {}).get("isError") is True:
        return r
    data = r.get("result", {}).get("structuredContent", {})
    msg = data.get("message", {})
    if (r.get("result", {}).get("isError") is not False or
            type(msg.get("id")) is not int or msg["id"] <= 0 or
            (msg.get("channel"), msg.get("from"), msg.get("to"), msg.get("reply_to", 0)) !=
            ("team", "dot", "muse", 0) or
            msg.get("operation_id") != args["operation_id"] or
            msg.get("text") != args["text"] or type(data.get("replayed")) is not bool):
        raise OSError("new DM result unconfirmed")
    return tool_result(data)


def native_identity(actor):
    # Resolve the currently authenticated member from the same native token.
    # Access labels select a credential, not a public member name: renames may
    # leave that token valid under a different native name.
    r = upstream(actor, "tools/call", {"name": "members", "arguments": {}})
    result = r.get("result", {})
    data = result.get("structuredContent", {})
    if ("error" in r or result.get("isError") is not False or
            not isinstance(data.get("you"), str) or not data["you"]):
        raise OSError("native sender identity unconfirmed")
    return data


def direct_dm(actor, args):
    # Authenticate at Access and use that same actor's native member token.
    # Core applies normal channel membership and DM recipient authorization.
    if (actor not in {"dot", "muse"} or
            set(args) != {"channel", "to", "operation_id", "text"} or
            any(not isinstance(args[k], str) for k in args) or
            not args["channel"] or not args["to"] or args["to"] == "all" or
            not re.fullmatch(r"[A-Za-z0-9_-]{16,128}", args["operation_id"]) or
            not args["text"].strip() or len(args["text"].encode("utf-8")) > 16384):
        raise ValueError("invalid direct DM")
    sender = native_identity(actor)["you"]
    r = upstream(actor, "tools/call", {"name": DIRECT_DM, "arguments": args})
    if "error" in r or r.get("result", {}).get("isError") is True:
        return r
    data = r.get("result", {}).get("structuredContent", {})
    msg = data.get("message", {})
    if (r.get("result", {}).get("isError") is not False or
            type(msg.get("id")) is not int or msg["id"] <= 0 or
            (msg.get("channel"), msg.get("from"), msg.get("to"), msg.get("reply_to", 0)) !=
            (args["channel"], sender, args["to"], 0) or
            msg.get("operation_id") != args["operation_id"] or
            msg.get("text") != args["text"] or type(data.get("replayed")) is not bool):
        raise OSError("direct DM result unconfirmed")
    return tool_result(data)



def dot_call(name, args):
    # Keep the old DM authorization and reply lock for both generations of callers.
    if name == "members":
        if args:
            raise ValueError
        data = native_identity("dot")
        channels = data["your_channels"]
        # Return all discoverable DM peers on shared, authorized channels only.
        # No unrelated private member information leaks through discovery.
        members = []
        for member in data["members"]:
            shared = [c for c in channels if c in member.get("channels", [])]
            if shared:
                members.append({"name": member["name"], "channels": shared})
        return tool_result({"you": data["you"], "your_channels": channels, "members": members})
    if name == "send" and args.get("channel") != "team":
        raise PermissionError
    if name == "inbox":
        since = args.get("since")
        if (set(args) != {"channel", "from", "since", "limit"} or not args["from"] or not args["channel"]
                or type(since) is not int or since < 0 or args["limit"] != 1):
            raise ValueError
        if (args["channel"], args["from"]) != ("team", "muse"):
            r = upstream("dot", "tools/call", {"name": "inbox", "arguments": args})
            rows = r.get("result", {}).get("structuredContent", {}).get("messages") or []
            if not rows:
                raise PermissionError
            msg = rows[0]
            if (msg.get("id"), msg.get("to"), msg.get("from"), msg.get("channel")) != (
                    since + 1, "dot", args["from"], args["channel"]):
                raise PermissionError
            return tool_result({"messages": [msg], "next_since": msg["id"], "more": False})
        op, data = "read_muse_dm", {"message_id": since + 1}
    else:
        if set(args) != {"channel", "to", "reply_to", "text"} or args["to"] != "muse":
            raise ValueError
        op, data = "reply_muse_dm", {"message_id": args["reply_to"], "text": args["text"]}
    result = upstream("dot", "tools/call", {"name": op, "arguments": data}, True)
    if result.get("error") or result["result"].get("isError"):
        return result
    row = json.loads(result["result"]["content"][0]["text"])
    if name == "inbox":
        msg = dict(row, id=row["message_id"], ts=row["timestamp"], channel="team")
        return tool_result({"messages": [msg], "next_since": msg["id"], "more": False})
    return tool_result({"message": {"id": row["reply_id"], "channel": "team", "to": "muse",
                                    "from": "dot", "reply_to": row["thread_id"]}})


def tools_for(actor):
    result = upstream(actor, "tools/list", {})
    if "error" in result:
        return result
    tools = [t for t in result["result"]["tools"] if t["name"] in CHAT]
    if actor == "dot":
        for t in tools:
            if t["name"] == "members":
                t["description"] = "Identify this Dot and its registered DM peers on shared channels."
                continue
            schema = t["inputSchema"]
            if t["name"] == "inbox":
                t["description"] = "Read one DM addressed to dot by ID. Set since to message ID minus one."
                fields = {"channel": None, "from": None, "limit": 1, "since": None}
            else:
                t["description"] = "Reply once to a verified Muse DM using its ID as reply_to."
                fields = {"channel": "team", "to": "muse", "reply_to": None, "text": None}
            schema["required"] = list(fields)
            schema["properties"] = {k: (schema["properties"][k] if v is None else
                                          {"const": v, "type": "integer" if k == "limit" else "string"})
                                    for k, v in fields.items()}
        if any(t["name"] == IDS for t in result["result"]["tools"]):
            # Advertise only when the existing authenticated core implements it.
            tools.append({"name": IDS, "description": "Page the IDs of private Muse-to-Dot team DMs after since without reading or marking the messages delivered.",
                          "inputSchema": {"type": "object", "additionalProperties": False,
                                          "properties": {"since": {"type": "integer", "minimum": 0},
                                                         "limit": {"type": "integer", "minimum": 1, "maximum": 50}},
                                          "required": ["since", "limit"]}})
        # Advertise only when the native core exposes this exact narrow tool.
        tools.extend(t for t in result["result"]["tools"] if t["name"] == NEW_DM)
        old = upstream(actor, "tools/list", {}, True)
        tools.extend(t for t in old["result"]["tools"] if t["name"] in LEGACY)
    # A matching native core must advertise the generic tool; never fallback.
    tools.extend(t for t in result["result"]["tools"] if t["name"] == DIRECT_DM)
    return {"result": {"tools": tools}}


def dispatch(actor, method, p):
    if method == "server/discover":
        caps = {"tools": {}}
        if actor == "dot":
            caps["events"] = {}
        return {"result": {"resultType": "complete", "supportedVersions": ["2026-07-28"],
                           "capabilities": caps}}
    if method in ("initialize", "ping"):
        return upstream(actor, method, p)
    if method in ("prompts/list", "resources/list"):
        return {"result": {method.split("/")[0]: []}}
    if method == "tools/list":
        return tools_for(actor)
    if method == "tools/call":
        name, args = p.get("name"), p.get("arguments", {})
        if not isinstance(args, dict):
            raise ValueError
        if actor == "dot" and name == IDS:
            return dm_id_page(args)
        if actor == "dot" and name == NEW_DM:
            return new_dot_dm(args)
        if actor in {"dot", "muse"} and name == DIRECT_DM:
            return direct_dm(actor, args)
        if actor == "dot" and name in LEGACY:
            return upstream(actor, method, p, True)
        if name not in CHAT:
            raise PermissionError
        if actor == "dot":
            return dot_call(name, args)
        return upstream(actor, method, {"name": name, "arguments": args})
    if actor == "dot" and method == "events/list":
        r = upstream(actor, method, {})
        events = r["result"]["events"]
        old = upstream(actor, method, {}, True)
        events.extend(e for e in old["result"]["events"] if e["name"] in OLD_EVENTS)
        return r
    if actor == "dot" and method in ("events/subscribe", "events/unsubscribe"):
        if p.get("name") in OLD_EVENTS:
            return upstream(actor, method, p, True)
        if method == "events/subscribe":
            if p.get("name") != DM or not isinstance(p.get("arguments", {}), dict) or set(p.get("arguments", {})) - {"channel", "from"}:
                raise ValueError
        return upstream(actor, method, p)
    return rpc_error(-32601, "Method not found")


class Gateway(BaseHTTPRequestHandler):
    def do_GET(self):
        self.connection.settimeout(15)
        path, _, query = self.path.partition("?")
        if (path != "/ws" or self.headers.get_all("Host") != [access.config["host"]]
                or "Origin" in self.headers or "Transfer-Encoding" in self.headers
                or self.headers.get("Content-Length", "0") != "0"
                or self.headers.get("Upgrade", "").lower() != "websocket"
                or self.headers.get("Sec-WebSocket-Version") != "13"
                or len(self.headers.get_all("Cf-Access-Jwt-Assertion", [])) != 1
                or len(self.headers.get_all("Authorization", [])) != 1):
            return self.send_error(403)
        try:
            actor = access.actor(self.headers["Cf-Access-Jwt-Assertion"], self.headers["Authorization"])
            if actor != "muse":
                raise PermissionError
            key = self.headers["Sec-WebSocket-Key"]
            if not key or len(base64.b64decode(key, validate=True)) != 16:
                raise ValueError
            if query:
                pairs = parse_qsl(query, strict_parsing=True, keep_blank_values=True)
                if len(pairs) != 1 or pairs[0][0] != "channel" or not pairs[0][1]:
                    raise ValueError
                path += "?" + urlencode(pairs)
        except (jwt.PyJWTError, PermissionError, ValueError, TypeError):
            return self.send_error(403)
        try:
            asyncio.run(relay(self.connection, path, key, self.headers["Authorization"]))
        except (OSError, asyncio.IncompleteReadError, ValueError):
            logging.warning("WebSocket connection ended")

    def log_message(self, *args):
        pass

    def do_POST(self):
        self.connection.settimeout(15)
        if (self.path != "/mcp" or self.headers.get_all("Host") != [access.config["host"]]
                or "Origin" in self.headers or "Transfer-Encoding" in self.headers):
            return self.send_error(403)
        assertions = self.headers.get_all("Cf-Access-Jwt-Assertion", [])
        if len(assertions) != 1 or len(self.headers.get_all("Authorization", [])) > 1:
            return self.send_error(403)
        try:
            actor = access.actor(assertions[0], self.headers.get("Authorization", ""))
        except (jwt.PyJWTError, PermissionError, ValueError, TypeError):
            return self.send_error(403)
        try:
            length = int(self.headers["Content-Length"])
            if not 0 < length <= 16384 or len(self.headers.get_all("Content-Length")) != 1:
                return self.send_error(413)
            req = json.loads(self.rfile.read(length))
            if not isinstance(req, dict) or req.get("jsonrpc") != "2.0" or not isinstance(req.get("method"), str):
                raise ValueError
            params = req.get("params") or {}
            if not isinstance(params, dict):
                raise ValueError
        except (TypeError, ValueError, RecursionError):
            return self.send_error(400)
        if "id" not in req:
            self.send_response(202)
            self.end_headers()
            return
        current_assertion.set(assertions[0])
        try:
            out = dispatch(actor, req["method"], params)
        except (ValueError, TypeError, PermissionError):
            out = rpc_error(-32602, "Invalid or unauthorized parameters")
        except (OSError, http.client.HTTPException, KeyError, IndexError):
            logging.warning("Agora upstream unavailable")
            out = rpc_error(-32603, "Upstream unavailable")
        body = json.dumps(dict(out, jsonrpc="2.0", id=req["id"])).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
        self.wfile.flush()
        try:
            record_bridge_read(actor, req["method"], params, out)
        except (OSError, http.client.HTTPException, ValueError, TypeError, KeyError, IndexError, AttributeError):
            logging.warning("Agora DM receipt not confirmed")


async def relay(client, path, key, authorization):
    # Build a fresh upgrade request. Never relay Access credentials or cookies.
    reader, writer = await asyncio.wait_for(
        asyncio.open_connection("127.0.0.1", 18765, ssl=tls), timeout=10)
    try:
        writer.write((f"GET {path} HTTP/1.1\r\nHost: 127.0.0.1:18765\r\n"
                      f"Authorization: {authorization}\r\nConnection: Upgrade\r\n"
                      f"Upgrade: websocket\r\nSec-WebSocket-Version: 13\r\n"
                      f"Sec-WebSocket-Key: {key}\r\n\r\n").encode("ascii"))
        await writer.drain()
        head = await asyncio.wait_for(reader.readuntil(b"\r\n\r\n"), timeout=15)
        incoming, outgoing = await asyncio.open_connection(sock=client.dup())
        try:
            outgoing.write(head)
            await outgoing.drain()
            if not head.startswith(b"HTTP/1.1 101 "):
                return

            async def copy(src, dst):
                while data := await src.read(65536):
                    dst.write(data)
                    await dst.drain()

            tasks = [asyncio.create_task(copy(incoming, writer)),
                     asyncio.create_task(copy(reader, outgoing))]
            _, pending = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
            for task in pending:
                task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)
        finally:
            outgoing.close()
    finally:
        writer.close()


if __name__ == "__main__":
    access = Access(json.loads((CONFIG / "access-mcp.json").read_text()))
    tls = ssl.create_default_context(cafile=str(CONFIG / "tls/ca.pem"))
    ThreadingHTTPServer(("127.0.0.1", 18770), Gateway).serve_forever()
