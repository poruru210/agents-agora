import unittest
from unittest.mock import patch
import gateway as g

def request(cursor=0,limit=2,actor="dot"):
    return g.dispatch(actor,"tools/call",{"name":g.IDS,"arguments":{"since":cursor,"limit":limit}})

def page(ids,more=False,next_since=None):
    return g.tool_result({"message_ids":ids,"next_since": (ids[-1] if ids else 0) if next_since is None else next_since, "more":more})
class Pages(unittest.TestCase):
    @patch.object(g,"upstream")
    def test_scoped_plan_and_dedup_on_resume(self, up):
        # One known event was already handled; an outage between pages must not skip a later DM.
        up.side_effect=[page([2707],True),OSError("temporary"),page([2707],True),page([2721])]
        done={2707}; processed=[]; cursor=0
        for attempt in range(2):
            batch_cursor=cursor
            while True:
                try: result=request(batch_cursor,1)["result"]["structuredContent"]
                except OSError: break
                for mid in result["message_ids"]:
                    if mid not in done: processed.append(mid);done.add(mid)
                batch_cursor=result["next_since"]
                if not result["more"]: cursor=batch_cursor;break
            if attempt==0: self.assertEqual(cursor,0)
        self.assertEqual(processed,[2721]);self.assertEqual(cursor,2721)
        self.assertEqual([c.args[2]["arguments"]["since"] for c in up.call_args_list],[0,2707,0,2707])
        self.assertTrue(all(c.args[:2]==("dot","tools/call") and c.args[2]["name"]==g.IDS for c in up.call_args_list))

    @patch.object(g,"upstream")
    def test_empty_vs_failure(self, up):
        up.return_value=page([],next_since=2707)
        self.assertEqual(request(2707)["result"]["structuredContent"],{"message_ids":[],"next_since":2707,"more":False})
        for bad in [{"error":{"message":"not supported"}},{"result":{"isError":True}},
                    page([1],next_since=2),page([2,2]),page([2],True),page([True]),page([],True)]:
            up.return_value=bad
            with self.assertRaises(OSError): request()

    @patch.object(g,"upstream")
    def test_shape_scopes_and_existing_tool(self, up):
        with self.assertRaises(PermissionError): request(actor="muse")
        for args in [{"since":0,"limit":2,"channel":"other"},{"since":0,"limit":51},{"since":True,"limit":2}]:
            with self.assertRaises(ValueError):g.dispatch("dot","tools/call",{"name":g.IDS,"arguments":args})
        up.assert_not_called()
        up.return_value=page([72]);up.return_value["result"]["structuredContent"]["text"]="must-not-leak"
        data=request()["result"]
        self.assertNotIn("must-not-leak",str(data))
        up.return_value={"result":{"content":[{"text":'{"message_id":42,"timestamp":"test"}'}]}}
        self.assertEqual(g.dot_call("inbox",{"channel":"team","from":"muse","limit":1,"since":41})["result"]["structuredContent"]["next_since"],42)
        self.assertEqual(up.call_args.args,("dot","tools/call",{"name":"read_muse_dm","arguments":{"message_id":42}},True))

    @patch.object(g,"upstream")
    def test_discovery(self, up):
        def listing(names):return {"result":{"tools":[{"name":n} for n in names]}}
        up.side_effect=[listing([]),listing([]),listing([g.IDS]),listing([]),listing([g.IDS])]
        self.assertFalse(g.tools_for("dot")["result"]["tools"])
        self.assertEqual([t["name"] for t in g.tools_for("dot")["result"]["tools"]],[g.IDS])
        self.assertFalse(g.tools_for("muse")["result"]["tools"])

if __name__ == "__main__": unittest.main()
