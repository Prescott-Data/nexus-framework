"""Several accounts per provider: resolve a named one, cache each on its own,
list, set the default, rename and disconnect."""

import json
import threading
import time
import unittest
import urllib.parse
from http.server import BaseHTTPRequestHandler, HTTPServer

from nexus_sdk import NexusClient, NexusClientOptions, TokenCache


class _Gateway(BaseHTTPRequestHandler):
    """A fake gateway that records each call."""

    calls: list = []

    def _handle(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length).decode() if length else ""
        url = urllib.parse.urlsplit(self.path)
        query = dict(urllib.parse.parse_qsl(url.query))
        self.calls.append({"method": self.command, "path": url.path, "query": query, "body": body})

        if url.path == "/v1/resolve":
            who = query.get("account", "default")
            payload = {"credentials": {"access_token": f"at-{who}", "token_type": "Bearer",
                                       "expires_at": time.time() + 3600}}
        elif url.path == "/v1/accounts":
            payload = {"accounts": [
                {"id": "a1", "provider_name": "google", "label": "ada@work", "is_default": True,
                 "external_id": "1077", "connection": {"id": "c1", "status": "active",
                                                       "scopes": ["s"], "health_status": "healthy"}},
                {"id": "a2", "provider_name": "google", "is_default": False},
            ]}
        elif self.command == "PATCH":
            sent = json.loads(body)
            payload = {"id": "a2", "provider_name": "google", "is_default": bool(sent.get("is_default")),
                       "label": sent.get("label")}
        elif self.command == "DELETE":
            payload = {"account_id": "a2", "was_default": False,
                       "connections": [{"connection_id": "c2", "token_deleted": True, "sessions_closed": 1}]}
        else:
            self.send_error(404)
            return
        data = json.dumps(payload).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_PATCH = do_DELETE = _handle

    def log_message(self, *args):
        pass


class AccountsTest(unittest.TestCase):
    def setUp(self):
        handler = type("Recording", (_Gateway,), {"calls": []})
        self.calls = handler.calls
        self.server = HTTPServer(("127.0.0.1", 0), handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        url = f"http://127.0.0.1:{self.server.server_address[1]}"
        self.client = NexusClient(NexusClientOptions(gateway_url=url))

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)

    def resolves(self):
        return [c for c in self.calls if c["path"] == "/v1/resolve"]

    def test_resolve_sends_the_account_only_when_named(self):
        self.client.resolve_token("ws", "google")
        self.client.resolve_token("ws", "google", account="ada@home")
        first, second = self.resolves()
        self.assertNotIn("account", first["query"])
        self.assertEqual(second["query"]["account"], "ada@home")

    def test_each_account_is_cached_on_its_own(self):
        cache = TokenCache()
        default = self.client.get_cached_token(cache, "ws", "google")
        home = self.client.get_cached_token(cache, "ws", "google", account="ada@home")
        self.assertEqual(default.access_token, "at-default")
        self.assertEqual(home.access_token, "at-ada@home", "a named account must not get the default's token")
        self.assertEqual(self.client.get_cached_token(cache, "ws", "google").access_token, "at-default")
        self.assertEqual(self.client.get_cached_token(cache, "ws", "google", "ada@home").access_token, "at-ada@home")
        self.assertEqual(len(self.resolves()), 2, "the second round comes from the cache")
        self.client.clear_token(cache, "ws", "google", account="ada@home")
        self.assertIsNone(cache.get("ws", "google", "ada@home"))
        self.assertIsNotNone(cache.get("ws", "google"), "clearing one account leaves the other")

    def test_list_accounts(self):
        accounts = self.client.list_accounts("ws", provider="google")
        self.assertEqual(self.calls[-1]["query"], {"workspace_id": "ws", "provider_name": "google"})
        self.assertEqual([a.id for a in accounts], ["a1", "a2"])
        self.assertTrue(accounts[0].is_default)
        self.assertEqual(accounts[0].label, "ada@work")
        self.assertEqual(accounts[0].connection.health_status, "healthy")
        self.assertIsNone(accounts[1].connection)

    def test_set_default_and_rename(self):
        account = self.client.set_default_account("a2", workspace_id="ws")
        self.assertTrue(account.is_default)
        self.assertEqual(self.calls[-1]["method"], "PATCH")
        self.assertEqual(self.calls[-1]["path"], "/v1/accounts/a2")
        self.assertEqual(json.loads(self.calls[-1]["body"]), {"is_default": True, "workspace_id": "ws"})
        self.client.rename_account("a2", "Home")
        self.assertEqual(json.loads(self.calls[-1]["body"]), {"label": "Home"})

    def test_disconnect_account(self):
        result = self.client.disconnect_account("a2", workspace_id="ws", reason="old")
        self.assertEqual(self.calls[-1]["query"], {"workspace_id": "ws", "reason": "old"})
        self.assertEqual(result.account_id, "a2")
        self.assertEqual(result.connections[0].connection_id, "c2")
        self.assertTrue(result.connections[0].token_deleted)
        self.assertEqual(result.connections[0].sessions_closed, 1)


if __name__ == "__main__":
    unittest.main()


class RequestConnectionChoiceTest(unittest.TestCase):
    def test_prompt_and_account_reach_the_gateway(self):
        from nexus_sdk import RequestConnectionInput
        seen = []

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get("Content-Length") or 0)
                seen.append(json.loads(self.rfile.read(length)))
                data = json.dumps({"authUrl": "http://p/auth", "connection_id": "c"}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = NexusClient(NexusClientOptions(gateway_url=f"http://127.0.0.1:{server.server_address[1]}"))
            client.request_connection(RequestConnectionInput(user_id="ws", provider_name="google", scopes=["s"],
                                                             return_url="http://x", prompt="select_account",
                                                             account_id="a1"))
            client.request_connection(RequestConnectionInput(user_id="ws", provider_name="google", scopes=["s"],
                                                             return_url="http://x"))
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=5)
        self.assertEqual(seen[0]["prompt"], "select_account")
        self.assertEqual(seen[0]["account_id"], "a1")
        self.assertNotIn("prompt", seen[1])
        self.assertNotIn("account_id", seen[1])
