"""End-to-end tests: a real proxyhop in front of a fake upstream proxy.

Everything here runs on loopback with ephemeral ports, so the tests exercise
the actual socket paths — including the failover that happens when an upstream
accepts a connection but then refuses to open the tunnel.
"""

import json
import socket
import socketserver
import sys
import threading
import tomllib
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from proxyhop.config import config_from_dict  # noqa: E402
from proxyhop.router import Router  # noqa: E402
from proxyhop.server import ProxyServer, parse_head, read_head, relay  # noqa: E402


def free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def serve(server: socketserver.BaseServer) -> threading.Thread:
    thread = threading.Thread(
        target=server.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True
    )
    thread.start()
    return thread


# ------------------------------------------------------------- fake peers


class EchoHandler(socketserver.BaseRequestHandler):
    def handle(self):
        self.request.settimeout(5)
        try:
            while True:
                chunk = self.request.recv(4096)
                if not chunk:
                    return
                self.request.sendall(chunk)
        except OSError:
            return


class EchoServer(socketserver.ThreadingTCPServer):
    daemon_threads = True
    allow_reuse_address = True


class OriginHandler(socketserver.BaseRequestHandler):
    """A minimal HTTP origin that records the request line it was given."""

    def handle(self):
        self.request.settimeout(5)
        try:
            head, _leftover = read_head(self.request)
        except OSError:
            return
        if not head:
            return
        method, target, _version, headers = parse_head(head)
        self.server.seen.append((method, target, dict(headers)))
        body = b"hello"
        self.request.sendall(
            b"HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s"
            % (len(body), body)
        )


class OriginServer(socketserver.ThreadingTCPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, *args, **kwargs):
        self.seen = []
        super().__init__(*args, **kwargs)


class FakeProxyHandler(socketserver.BaseRequestHandler):
    def handle(self):
        self.request.settimeout(5)
        try:
            head, leftover = read_head(self.request)
        except OSError:
            return
        if not head:
            return
        method, target, _version, headers = parse_head(head)
        header_map = {name.lower(): value for name, value in headers}
        self.server.seen.append((method, target, header_map))

        if self.server.mode == "refuse":
            self.request.sendall(b"HTTP/1.1 403 Forbidden\r\n\r\n")
            return
        if self.server.mode == "hangup":
            return
        if method != "CONNECT":
            # Plain HTTP forwarded in absolute form; a canned reply is enough to
            # prove proxyhop passed it through untouched.
            body = b"from-proxy"
            self.request.sendall(
                b"HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s"
                % (len(body), body)
            )
            return

        host, _, port = target.rpartition(":")
        try:
            remote = socket.create_connection((host, int(port)), timeout=5)
        except OSError:
            self.request.sendall(b"HTTP/1.1 502 Bad Gateway\r\n\r\n")
            return
        with remote:
            remote.settimeout(5)
            self.request.sendall(b"HTTP/1.1 200 Connection established\r\n\r\n")
            if leftover:
                remote.sendall(leftover)
            relay(self.request, remote)


class FakeProxy(socketserver.ThreadingTCPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, *args, mode="tunnel", **kwargs):
        self.mode = mode
        self.seen = []
        super().__init__(*args, **kwargs)


# ------------------------------------------------------------- base class


class ProxyhopTestCase(unittest.TestCase):
    def start_echo(self) -> tuple[str, int]:
        server = EchoServer(("127.0.0.1", 0), EchoHandler)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        serve(server)
        return server.server_address[0], server.server_address[1]

    def start_origin(self) -> OriginServer:
        server = OriginServer(("127.0.0.1", 0), OriginHandler)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        serve(server)
        return server

    def start_fake_proxy(self, mode="tunnel") -> FakeProxy:
        server = FakeProxy(("127.0.0.1", 0), FakeProxyHandler, mode=mode)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        serve(server)
        return server

    def start_proxyhop(self, config_text: str) -> tuple[tuple[str, int], Router]:
        config = config_from_dict(tomllib.loads(config_text))
        router = Router(config)
        server = ProxyServer(config, router)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        serve(server)
        return (config.listen_host, config.listen_port), router

    # ------------------------------------------------------------ clients

    def connect(self, proxy_addr, target: str):
        sock = socket.create_connection(proxy_addr, timeout=5)
        self.addCleanup(sock.close)
        sock.settimeout(5)
        sock.sendall(
            f"CONNECT {target} HTTP/1.1\r\nHost: {target}\r\n\r\n".encode("ascii")
        )
        head, leftover = read_head(sock)
        status = head.split(b"\r\n", 1)[0].decode("ascii", "replace")
        return sock, status, leftover

    def http_get(self, proxy_addr, url: str) -> tuple[str, bytes]:
        sock = socket.create_connection(proxy_addr, timeout=5)
        self.addCleanup(sock.close)
        sock.settimeout(5)
        host = url.split("//", 1)[1].split("/", 1)[0]
        sock.sendall(
            f"GET {url} HTTP/1.1\r\nHost: {host}\r\n\r\n".encode("ascii")
        )
        head, leftover = read_head(sock)
        chunks = [leftover]
        while True:
            chunk = sock.recv(4096)
            if not chunk:
                break
            chunks.append(chunk)
        status = head.split(b"\r\n", 1)[0].decode("ascii", "replace")
        return status, b"".join(chunks)

    def assert_tunnel_echoes(self, sock, payload=b"ping\n"):
        sock.sendall(payload)
        self.assertEqual(sock.recv(len(payload)), payload)


# ----------------------------------------------------------------- tests


class ConnectTests(ProxyhopTestCase):
    def test_tunnel_goes_through_a_reachable_upstream(self):
        echo_host, echo_port = self.start_echo()
        upstream = self.start_fake_proxy()
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [[profile]]
            name = "work"
            upstream = "http://127.0.0.1:{upstream.server_address[1]}"
            [routing]
            direct_hosts = []
            """
        )

        sock, status, _ = self.connect(addr, f"{echo_host}:{echo_port}")
        self.assertIn("200", status)
        self.assert_tunnel_echoes(sock)

        self.assertEqual(len(upstream.seen), 1)
        method, target, _headers = upstream.seen[0]
        self.assertEqual(method, "CONNECT")
        self.assertEqual(target, f"{echo_host}:{echo_port}")

    def test_tunnel_goes_direct_when_the_upstream_is_unreachable(self):
        echo_host, echo_port = self.start_echo()
        dead = free_port()
        addr, router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [[profile]]
            name = "work"
            upstream = "http://127.0.0.1:{dead}"
            [routing]
            direct_hosts = []
            """
        )
        self.assertTrue(router.decide().is_direct)

        sock, status, _ = self.connect(addr, f"{echo_host}:{echo_port}")
        self.assertIn("200", status)
        self.assert_tunnel_echoes(sock)

    def test_upstream_that_refuses_connect_is_cooled_down_and_bypassed(self):
        echo_host, echo_port = self.start_echo()
        upstream = self.start_fake_proxy(mode="refuse")
        addr, router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [[profile]]
            name = "work"
            upstream = "http://127.0.0.1:{upstream.server_address[1]}"
            [routing]
            direct_hosts = []
            """
        )
        # The upstream accepts TCP, so it is chosen first...
        self.assertEqual(router.decide().profile, "work")

        sock, status, _ = self.connect(addr, f"{echo_host}:{echo_port}")
        self.assertIn("200", status, "proxyhop should have retried directly")
        self.assert_tunnel_echoes(sock)

        self.assertEqual(len(upstream.seen), 1, "it tried the upstream exactly once")
        self.assertTrue(
            router.decide().is_direct, "the refusing upstream is now cooling down"
        )

    def test_connect_to_a_dead_target_reports_502(self):
        dead_target = free_port()
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [routing]
            direct_hosts = []
            """
        )
        _sock, status, _ = self.connect(addr, f"127.0.0.1:{dead_target}")
        self.assertIn("502", status)

    def test_credentials_are_sent_to_the_upstream(self):
        echo_host, echo_port = self.start_echo()
        upstream = self.start_fake_proxy()
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [[profile]]
            name = "work"
            upstream = "http://alice:s3cret@127.0.0.1:{upstream.server_address[1]}"
            [routing]
            direct_hosts = []
            """
        )
        sock, status, _ = self.connect(addr, f"{echo_host}:{echo_port}")
        self.assertIn("200", status)
        self.assert_tunnel_echoes(sock)

        _method, _target, headers = upstream.seen[0]
        self.assertEqual(headers.get("proxy-authorization"), "Basic YWxpY2U6czNjcmV0")

    def test_direct_hosts_bypasses_a_working_upstream(self):
        echo_host, echo_port = self.start_echo()
        upstream = self.start_fake_proxy()
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [[profile]]
            name = "work"
            upstream = "http://127.0.0.1:{upstream.server_address[1]}"
            [routing]
            direct_hosts = ["127.0.0.1"]
            """
        )
        sock, status, _ = self.connect(addr, f"{echo_host}:{echo_port}")
        self.assertIn("200", status)
        self.assert_tunnel_echoes(sock)
        self.assertEqual(upstream.seen, [], "the upstream was never touched")

    def test_data_pipelined_behind_connect_is_not_lost(self):
        echo_host, echo_port = self.start_echo()
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [routing]
            direct_hosts = []
            """
        )
        sock = socket.create_connection(addr, timeout=5)
        self.addCleanup(sock.close)
        sock.settimeout(5)
        target = f"{echo_host}:{echo_port}"
        # One write carrying the CONNECT and the first payload byte together.
        sock.sendall(
            f"CONNECT {target} HTTP/1.1\r\nHost: {target}\r\n\r\nearly".encode("ascii")
        )
        head, _leftover = read_head(sock)
        self.assertIn(b"200", head)
        self.assertEqual(sock.recv(5), b"early")


class PlainHttpTests(ProxyhopTestCase):
    def test_absolute_form_is_rewritten_when_going_direct(self):
        origin = self.start_origin()
        port = origin.server_address[1]
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [routing]
            direct_hosts = []
            """
        )
        status, body = self.http_get(addr, f"http://127.0.0.1:{port}/greet?x=1")
        self.assertIn("200", status)
        self.assertIn(b"hello", body)

        method, target, headers = origin.seen[0]
        self.assertEqual(method, "GET")
        self.assertEqual(target, "/greet?x=1", "the origin must see origin-form")
        self.assertNotIn("proxy-connection", {k.lower() for k in headers})

    def test_absolute_form_is_passed_through_to_the_upstream(self):
        upstream = self.start_fake_proxy()
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            [[profile]]
            name = "work"
            upstream = "http://127.0.0.1:{upstream.server_address[1]}"
            [routing]
            direct_hosts = []
            """
        )
        status, body = self.http_get(addr, "http://example.com/thing")
        self.assertIn("200", status)
        self.assertIn(b"from-proxy", body)

        method, target, _headers = upstream.seen[0]
        self.assertEqual(method, "GET")
        self.assertEqual(
            target, "http://example.com/thing", "the proxy must see absolute form"
        )


class LocalEndpointTests(ProxyhopTestCase):
    def test_status_reports_the_current_route(self):
        upstream = self.start_fake_proxy()
        listen_port = free_port()
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{listen_port}"
            [[profile]]
            name = "work"
            upstream = "http://127.0.0.1:{upstream.server_address[1]}"
            """
        )
        # /status is origin-form, so proxyhop answers it itself rather than
        # treating it as something to proxy.
        sock = socket.create_connection(addr, timeout=5)
        self.addCleanup(sock.close)
        sock.settimeout(5)
        sock.sendall(b"GET /status HTTP/1.1\r\nHost: proxyhop\r\n\r\n")
        head, leftover = read_head(sock)
        chunks = [leftover]
        while True:
            chunk = sock.recv(4096)
            if not chunk:
                break
            chunks.append(chunk)
        self.assertIn(b"200", head.split(b"\r\n", 1)[0])
        payload = json.loads(b"".join(chunks))
        self.assertEqual(payload["profile"], "work")
        self.assertEqual(payload["listen"], f"127.0.0.1:{listen_port}")

    def test_an_unknown_path_explains_what_proxyhop_is(self):
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            """
        )
        sock = socket.create_connection(addr, timeout=5)
        self.addCleanup(sock.close)
        sock.sendall(b"GET /favicon.ico HTTP/1.1\r\nHost: x\r\n\r\n")
        head, leftover = read_head(sock)
        self.assertIn(b"404", head)
        self.assertIn(b"proxyhop is a proxy", leftover + sock.recv(4096))

    def test_a_malformed_request_line_gets_a_400(self):
        addr, _router = self.start_proxyhop(
            f"""
            listen = "127.0.0.1:{free_port()}"
            """
        )
        sock = socket.create_connection(addr, timeout=5)
        self.addCleanup(sock.close)
        sock.sendall(b"NONSENSE\r\n\r\n")
        head, _leftover = read_head(sock)
        self.assertIn(b"400", head)


if __name__ == "__main__":
    unittest.main()
