"""The proxy itself.

proxyhop speaks just enough HTTP to be a forward proxy:

* ``CONNECT host:port`` — the path everything HTTPS takes. proxyhop opens the
  tunnel either directly or through the chosen upstream, answers 200, and then
  moves bytes without looking at them. It never terminates TLS, so no
  certificate of its own is involved.
* ``GET http://host/path`` — absolute-form plain HTTP, rewritten to origin-form
  when going direct and passed through untouched when going upstream.
* ``GET /status`` — proxyhop's own state, as JSON, for the CLI.

When an upstream connection fails, the upstream is put in cooldown and the
request is retried once on whatever the router picks next. That retry is what
makes walking out of the office invisible to the apps.
"""

from __future__ import annotations

import contextlib
import json
import logging
import socket
import socketserver
import threading
from urllib.parse import urlsplit

from .config import MAX_HEAD_BYTES, Config, Upstream
from .router import Router

log = logging.getLogger("proxyhop")

_CHUNK = 64 * 1024
_HOP_BY_HOP = frozenset(
    {
        "proxy-connection",
        "proxy-authorization",
        "keep-alive",
        "te",
        "trailer",
        "transfer-encoding",
        "upgrade",
    }
)


class ProtocolError(Exception):
    """The client sent something proxyhop will not act on."""

    def __init__(self, message: str, status: int = 400) -> None:
        super().__init__(message)
        self.status = status
        self.message = message


class RemoteError(Exception):
    """proxyhop could not reach the far end."""

    def __init__(self, message: str, status: int = 502) -> None:
        super().__init__(message)
        self.status = status
        self.message = message


# ----------------------------------------------------------- HTTP pieces


def read_head(sock: socket.socket, limit: int = MAX_HEAD_BYTES) -> tuple[bytes, bytes]:
    """Read up to the end of the request head.

    Returns ``(head, leftover)`` where leftover is whatever arrived after the
    blank line — a request body, or a TLS ClientHello a client optimistically
    pipelined behind its CONNECT. That leftover must be forwarded, so it is
    handed back rather than buffered away.
    """
    buf = bytearray()
    while True:
        index = buf.find(b"\r\n\r\n")
        if index != -1:
            return bytes(buf[: index + 4]), bytes(buf[index + 4 :])
        if len(buf) > limit:
            raise ProtocolError("request head too large", 431)
        try:
            chunk = sock.recv(_CHUNK)
        except OSError as exc:
            raise ProtocolError(f"could not read request: {exc}") from exc
        if not chunk:
            if not buf:
                return b"", b""
            raise ProtocolError("connection closed mid-request")
        buf += chunk


def parse_head(head: bytes) -> tuple[str, str, str, list[tuple[str, str]]]:
    """Split a request head into method, target, version and headers."""
    try:
        text = head.decode("iso-8859-1")
    except UnicodeDecodeError as exc:  # pragma: no cover - latin-1 never fails
        raise ProtocolError("request head is not decodable") from exc
    lines = text.split("\r\n")
    parts = lines[0].split()
    if len(parts) != 3:
        raise ProtocolError(f"malformed request line: {lines[0]!r}")
    method, target, version = parts
    headers: list[tuple[str, str]] = []
    for line in lines[1:]:
        if not line:
            break
        name, sep, value = line.partition(":")
        if not sep:
            raise ProtocolError(f"malformed header line: {line!r}")
        headers.append((name.strip(), value.strip()))
    return method.upper(), target, version, headers


def build_head(
    request_line: str,
    headers: list[tuple[str, str]],
    *,
    drop: frozenset[str] = frozenset(),
    add: list[tuple[str, str]] | None = None,
) -> bytes:
    """Reassemble a request head, dropping and adding the named headers."""
    kept = [(n, v) for n, v in headers if n.lower() not in drop]
    kept.extend(add or [])
    lines = [request_line, *(f"{n}: {v}" for n, v in kept), "", ""]
    return "\r\n".join(lines).encode("iso-8859-1")


def split_hostport(target: str, default_port: int) -> tuple[str, int]:
    """Parse ``host:port``, ``[v6]:port``, ``host`` or ``[v6]``."""
    text = target.strip()
    if not text:
        raise ProtocolError("empty authority")
    if text.startswith("["):
        close = text.find("]")
        if close == -1:
            raise ProtocolError(f"malformed authority: {target!r}")
        host = text[1:close]
        rest = text[close + 1 :]
        if not rest:
            return host, default_port
        if not rest.startswith(":"):
            raise ProtocolError(f"malformed authority: {target!r}")
        return host, _port(rest[1:], target)
    host, sep, port = text.rpartition(":")
    if not sep:
        return text, default_port
    return host, _port(port, target)


def _port(value: str, target: str) -> int:
    try:
        port = int(value)
    except ValueError:
        raise ProtocolError(f"malformed port in {target!r}") from None
    if not 1 <= port <= 65535:
        raise ProtocolError(f"port out of range in {target!r}")
    return port


# ---------------------------------------------------------------- relay


def _pump(src: socket.socket, dst: socket.socket) -> None:
    try:
        while True:
            chunk = src.recv(_CHUNK)
            if not chunk:
                break
            dst.sendall(chunk)
    except OSError:
        pass
    finally:
        with contextlib.suppress(OSError):
            dst.shutdown(socket.SHUT_WR)


def relay(a: socket.socket, b: socket.socket) -> None:
    """Move bytes both ways until either side closes or goes idle."""
    backward = threading.Thread(target=_pump, args=(b, a), daemon=True)
    backward.start()
    _pump(a, b)
    backward.join()


# -------------------------------------------------------------- handler


class ProxyHandler(socketserver.BaseRequestHandler):
    server: ProxyServer

    def handle(self) -> None:
        sock: socket.socket = self.request
        sock.settimeout(self.server.config.idle_timeout)
        try:
            head, leftover = read_head(sock)
            if not head:
                return
            method, target, version, headers = parse_head(head)
            if method == "CONNECT":
                self._handle_connect(target, leftover)
            elif "://" in target:
                self._handle_absolute(method, target, version, headers, leftover)
            else:
                self._handle_local(method, target)
        except ProtocolError as exc:
            log.warning("bad request from %s: %s", self._peer(), exc.message)
            self._respond(exc.status, exc.message)
        except RemoteError as exc:
            log.warning("%s", exc.message)
            self._respond(exc.status, exc.message)
        except OSError as exc:
            log.debug("connection from %s ended: %s", self._peer(), exc)

    # ------------------------------------------------------- operations

    def _handle_connect(self, target: str, leftover: bytes) -> None:
        host, port = split_hostport(target, 443)
        remote, upstream = self._open(host, port, connect_tunnel=True)
        with remote:
            self.request.sendall(b"HTTP/1.1 200 Connection established\r\n\r\n")
            if leftover:
                remote.sendall(leftover)
            log.info("CONNECT %s:%s via %s", host, port, upstream.label)
            relay(self.request, remote)

    def _handle_absolute(
        self,
        method: str,
        target: str,
        version: str,
        headers: list[tuple[str, str]],
        leftover: bytes,
    ) -> None:
        parts = urlsplit(target)
        if parts.scheme != "http":
            raise ProtocolError(
                f"cannot proxy {parts.scheme}:// in absolute form; use CONNECT", 501
            )
        if not parts.hostname:
            raise ProtocolError(f"no host in {target!r}")
        port = parts.port or 80
        remote, upstream = self._open(parts.hostname, port, connect_tunnel=False)
        with remote:
            if upstream.is_direct:
                path = parts.path or "/"
                if parts.query:
                    path = f"{path}?{parts.query}"
                head = build_head(
                    f"{method} {path} {version}",
                    headers,
                    drop=_HOP_BY_HOP | {"connection"},
                    add=[("Connection", "close")],
                )
            else:
                add = [("Connection", "close")]
                credentials = upstream.proxy_authorization()
                if credentials:
                    add.append(("Proxy-Authorization", credentials))
                head = build_head(
                    f"{method} {target} {version}",
                    headers,
                    drop=_HOP_BY_HOP | {"connection"},
                    add=add,
                )
            remote.sendall(head)
            if leftover:
                remote.sendall(leftover)
            log.info("%s %s via %s", method, target, upstream.label)
            relay(self.request, remote)

    def _handle_local(self, method: str, target: str) -> None:
        path = urlsplit(target).path or "/"
        if method not in ("GET", "HEAD"):
            raise ProtocolError(f"{method} is not supported on {path}", 405)
        if path == "/status":
            body = json.dumps(self.server.router.snapshot(), indent=2) + "\n"
            self._respond(200, body, content_type="application/json")
            return
        if path in ("/healthz", "/health"):
            self._respond(200, "ok\n")
            return
        raise ProtocolError(
            "proxyhop is a proxy, not a web server."
            " Point HTTP_PROXY/HTTPS_PROXY at it, or try /status.",
            404,
        )

    # ---------------------------------------------------------- helpers

    def _open(
        self, host: str, port: int, *, connect_tunnel: bool
    ) -> tuple[socket.socket, Upstream]:
        """Open a connection to host:port, retrying once past a dead upstream."""
        router = self.server.router
        tried: list[str] = []
        for attempt in (0, 1):
            upstream, why = router.upstream_for_host(host)
            if upstream.label in tried:
                break
            tried.append(upstream.label)
            try:
                if upstream.is_direct:
                    return self._connect_direct(host, port), upstream
                return (
                    self._connect_via_upstream(
                        upstream, host, port, tunnel=connect_tunnel
                    ),
                    upstream,
                )
            except RemoteError as exc:
                if upstream.is_direct or attempt == 1:
                    raise
                log.warning(
                    "upstream %s failed (%s via %s); cooling it down and retrying",
                    upstream.label,
                    exc.message,
                    why,
                )
                router.report_failure(upstream)
        raise RemoteError(f"no usable route to {host}:{port}", 503)

    def _connect_direct(self, host: str, port: int) -> socket.socket:
        timeout = self.server.config.connect_timeout
        try:
            sock = socket.create_connection((host, port), timeout=timeout)
        except OSError as exc:
            raise RemoteError(f"direct connection to {host}:{port} failed: {exc}") from exc
        sock.settimeout(self.server.config.idle_timeout)
        return sock

    def _connect_via_upstream(
        self, upstream: Upstream, host: str, port: int, *, tunnel: bool
    ) -> socket.socket:
        assert upstream.host is not None and upstream.port is not None
        config = self.server.config
        try:
            sock = socket.create_connection(
                (upstream.host, upstream.port), timeout=config.connect_timeout
            )
        except OSError as exc:
            raise RemoteError(f"cannot reach proxy {upstream.label}: {exc}") from exc
        sock.settimeout(config.idle_timeout)
        if not tunnel:
            return sock
        try:
            authority = f"[{host}]:{port}" if ":" in host else f"{host}:{port}"
            lines = [f"CONNECT {authority} HTTP/1.1", f"Host: {authority}"]
            credentials = upstream.proxy_authorization()
            if credentials:
                lines.append(f"Proxy-Authorization: {credentials}")
            sock.sendall(("\r\n".join([*lines, "", ""])).encode("iso-8859-1"))
            head, leftover = read_head(sock)
            if not head:
                raise RemoteError(f"proxy {upstream.label} closed the connection")
            status_line = head.split(b"\r\n", 1)[0].decode("iso-8859-1", "replace")
            code = self._status_code(status_line)
            if not 200 <= code < 300:
                raise RemoteError(
                    f"proxy {upstream.label} refused CONNECT {authority}: {status_line}"
                )
            if leftover:
                # A compliant proxy sends nothing before the tunnel opens.
                raise RemoteError(
                    f"proxy {upstream.label} sent data before the tunnel opened"
                )
        except (RemoteError, ProtocolError):
            sock.close()
            raise
        except OSError as exc:
            sock.close()
            raise RemoteError(f"proxy {upstream.label} handshake failed: {exc}") from exc
        return sock

    @staticmethod
    def _status_code(status_line: str) -> int:
        parts = status_line.split()
        if len(parts) < 2 or not parts[1].isdigit():
            raise RemoteError(f"unreadable proxy response: {status_line!r}")
        return int(parts[1])

    def _respond(
        self, status: int, body: str, *, content_type: str = "text/plain; charset=utf-8"
    ) -> None:
        reason = {
            200: "OK",
            400: "Bad Request",
            404: "Not Found",
            405: "Method Not Allowed",
            431: "Request Header Fields Too Large",
            501: "Not Implemented",
            502: "Bad Gateway",
            503: "Service Unavailable",
        }.get(status, "Error")
        payload = body.encode("utf-8")
        head = (
            f"HTTP/1.1 {status} {reason}\r\n"
            f"Content-Type: {content_type}\r\n"
            f"Content-Length: {len(payload)}\r\n"
            "Connection: close\r\n"
            "\r\n"
        ).encode("iso-8859-1")
        with contextlib.suppress(OSError):
            self.request.sendall(head + payload)

    def _peer(self) -> str:
        try:
            host, port = self.client_address[:2]
        except (TypeError, ValueError):  # pragma: no cover - defensive
            return "?"
        return f"{host}:{port}"


class ProxyServer(socketserver.ThreadingTCPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, config: Config, router: Router) -> None:
        self.config = config
        self.router = router
        if ":" in config.listen_host:
            self.address_family = socket.AF_INET6
        super().__init__((config.listen_host, config.listen_port), ProxyHandler)

    def handle_error(self, request, client_address) -> None:  # noqa: D102
        log.debug("unhandled error serving %s", client_address, exc_info=True)
