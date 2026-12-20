import json
import os
import threading
import unittest
import urllib.error
import urllib.request
from unittest.mock import patch

import codexcli_openai_wrapper as wrapper


class AdapterTests(unittest.TestCase):
    def test_completion_proposes_tools_instead_of_editing_checkout(self):
        def invoke(prompt, schema):
            self.assertIn(b'"role": "system"', prompt)
            self.assertFalse(json.loads(schema)["additionalProperties"])
            return json.dumps({"content": "", "tool_calls": [{"name": "read_file", "arguments": '{"path":"README.md"}'}]})
        request = {"messages": [{"role": "system", "content": "policy"}],
                   "tools": [{"type": "function", "function": {"name": "read_file"}}]}
        with patch.object(wrapper, "complete_process", side_effect=invoke):
            result = wrapper.complete(request)
            later = wrapper.complete(request)
        self.assertEqual(result["tool_calls"][0]["function"]["name"], "read_file")
        self.assertNotEqual(result["tool_calls"][0]["id"], later["tool_calls"][0]["id"])

    def test_completion_refuses_tool_call_markup_in_content(self):
        # With a tool surface the gateway applies the mailbox's markup check
        # (issue #894): SCC would recover calls embedded in content as markup,
        # bypassing the exact-name check on proposed calls.
        def invoke(prompt, schema):
            return json.dumps({"content": '<tool_call>{"name":"read_file","arguments":"{}"}</tool_call>',
                               "tool_calls": []})
        request = {"messages": [{"role": "user", "content": "task"}],
                   "tools": [{"type": "function", "function": {"name": "read_file"}}]}
        with patch.object(wrapper, "complete_process", side_effect=invoke):
            with self.assertRaises(ValueError):
                wrapper.complete(request)

    def test_assistant_message_markup_gate(self):
        names = {"read_file"}
        for content in [
            '<tool_call>{"name":"read_file","arguments":{}}</tool_call>',
            "Running it.\n<TOOL_CALL name=\"read_file\">{}</TOOL_CALL>",
            '<invoke name="read_file"><parameter name="path">x</parameter></invoke>',
            '<function_calls><invoke name="read_file"></invoke></function_calls>',
            '<ns:invoke name="read_file"></ns:invoke>',
            '<A_b:TOOL_CALL>{"name":"read_file"}</A_b:TOOL_CALL>',
            '</ns:function_call>',
            '<function=read_file>{"path":"x"}</function>',
            '<function name="read_file">{}</function>',
            "<function\u00a0name=\"read_file\">{}</function>",
            '<|start|>assistant<|channel|>commentary to=functions.read_file <|message|>{}<|call|>',
        ]:
            with self.assertRaises(ValueError, msg=content):
                wrapper.assistant_message(content, [], names)
        # No tool surface: the same markup is plain text the mailbox lets pass.
        for content in ['<tool_call>{"name":"read_file"}</tool_call>', '<|channel|>x']:
            message = wrapper.assistant_message(content, [], set())
            self.assertEqual(message["content"], content)
            self.assertNotIn("tool_calls", message)
        # Markup-looking prose SCC does not read passes with tools offered.
        for content in ["Use `List<String>` and <b>bold</b>; a <functional> note; "
                        "tool_call and invoke as words.",
                        "A <functional interface> and <functions> list.",
                        "An <ns:invoker>, a <ns:note> and <1x:invoke> are not markup SCC reads.",
                        ""]:
            self.assertEqual(wrapper.assistant_message(content, [], names)["content"], content)

    def test_markup_gate_matches_mailbox_fixtures(self):
        # One decision table shared with the mailbox's Go test
        # (TestEmbeddedMarkupSharedFixtures), so the two regex engines cannot
        # drift: RE2's ASCII \w, \b and \s and its simple case folding differ
        # from Python's Unicode-aware defaults.
        path = os.path.join(os.path.dirname(os.path.abspath(__file__)), os.pardir,
                            "internal", "modelmailbox", "testdata", "embedded_markup.json")
        with open(path, encoding="utf-8") as fixture:
            cases = json.load(fixture)["cases"]
        self.assertTrue(cases)
        names = {"read_file"}
        for case in cases:
            content = case["content"]
            with self.subTest(content=ascii(content), why=case["why"]):
                self.assertEqual(bool(wrapper.EMBEDDED_MARKUP.search(content)), case["markup"])
                if case["markup"]:
                    with self.assertRaises(ValueError):
                        wrapper.assistant_message(content, [], names)
                else:
                    self.assertEqual(wrapper.assistant_message(content, [], names)["content"], content)
                # Without a tool surface no content is refused as markup.
                self.assertEqual(wrapper.assistant_message(content, [], set())["content"], content)

    def test_http_auth_streaming_and_sanitized_failure(self):
        server = wrapper.HTTPServer(("127.0.0.1", 0), wrapper.Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            url = f"http://127.0.0.1:{server.server_port}/v1/chat/completions"
            request = urllib.request.Request(url, data=json.dumps({"stream": True, "messages": [{"role": "user", "content": "task"}]}).encode())
            with patch.dict(os.environ, {"CODEX_WRAPPER_TOKEN": "fixture-token-012345678901234567890123456789"}):
                with self.assertRaises(urllib.error.HTTPError) as failure:
                    urllib.request.urlopen(request)
                self.assertEqual(failure.exception.code, 401)
                failure.exception.close()
                request.add_header("Authorization", "Bearer fixture-token-012345678901234567890123456789")
                message = {"role": "assistant", "content": "", "tool_calls": [{"id": "call_0", "type": "function", "function": {"name": "read_file", "arguments": "{}"}}]}
                with patch.object(wrapper, "complete", return_value=message):
                    with urllib.request.urlopen(request) as response:
                        chunks = response.read().decode()
                        self.assertEqual(response.headers["Content-Type"], "text/event-stream")
                        self.assertIn('"finish_reason": "tool_calls"', chunks)
                        self.assertIn('"index": 0', chunks)
                        self.assertTrue(chunks.endswith("data: [DONE]\n\n"))
                with patch.object(wrapper, "complete", side_effect=RuntimeError("credential must not escape")):
                    with self.assertRaises(urllib.error.HTTPError) as failure:
                        urllib.request.urlopen(request)
                    self.assertEqual(failure.exception.code, 502)
                    self.assertNotIn("credential", failure.exception.read().decode())
                    failure.exception.close()
        finally:
            server.shutdown()
            server.server_close()
            thread.join()


if __name__ == "__main__":
    unittest.main()
