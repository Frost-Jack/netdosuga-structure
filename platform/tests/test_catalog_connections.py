"""Loopback-only regressions for the L-01 API user's HTTP connections."""

import json
from http.client import RemoteDisconnected
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import socket
import threading
import unittest
from unittest.mock import patch

import acceptance_load


class CatalogConnectionsTest(unittest.TestCase):
    def setUp(self):
        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            def do_GET(self):
                self.server.paths.append(self.path)
                if self.path == "/disconnect":
                    self.close_connection = True
                    self.connection.shutdown(socket.SHUT_RDWR)
                    return
                payload = json.dumps({"offers": [{"status": "PUBLISHED"}]}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.send_header("X-Gateway-Instance", "fixture-a")
                self.end_headers()
                self.wfile.write(payload)
            def log_message(self, *args):
                pass
        class Server(ThreadingHTTPServer):
            connections = 0
            def get_request(self):
                result = super().get_request()
                self.connections += 1
                return result
        self.server = Server(("127.0.0.1", 0), Handler)
        self.server.paths = []
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.base = "http://127.0.0.1:" + str(self.server.server_port)

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()

    def client(self):
        return acceptance_load.CatalogHTTPClient(self.base)

    def test_three_gets_reuse_one_connection_and_read_full_response(self):
        client = self.client()
        try:
            for index in range(3):
                status, data, headers = client.get("/catalog?index=" + str(index))
                self.assertEqual(status, 200)
                self.assertEqual(data, {"offers": [{"status": "PUBLISHED"}]})
                self.assertEqual(headers.get("X-Gateway-Instance"), "fixture-a")
            self.assertEqual(self.server.connections, 1)
            self.assertEqual(client.connections, 1)
        finally:
            client.close()

    def test_reuse_avoids_controlled_ephemeral_address_exhaustion(self):
        original = socket.create_connection
        attempts = 0
        def limited(*args, **kwargs):
            nonlocal attempts
            attempts += 1
            if attempts > 2:
                raise OSError(10048, "fixture address exhaustion")
            return original(*args, **kwargs)
        client = self.client()
        try:
            with patch.object(client, "_create_connection", side_effect=limited):
                for _ in range(3):
                    self.assertEqual(client.get("/catalog")[0], 200)
            self.assertEqual(attempts, 1)
        finally:
            client.close()

    def test_disconnect_is_not_retried_and_next_iteration_connects_once(self):
        client = self.client()
        try:
            client.get("/catalog")
            with self.assertRaises(RemoteDisconnected):
                client.get("/disconnect")
            self.assertIsNone(client.sock)
            self.assertEqual(client.connections, 1)
            self.assertEqual(self.server.paths, ["/catalog", "/disconnect"])
            client.get("/catalog")
            self.assertEqual(self.server.paths, ["/catalog", "/disconnect", "/catalog"])
            self.assertEqual(self.server.connections, 2)
        finally:
            client.close()
