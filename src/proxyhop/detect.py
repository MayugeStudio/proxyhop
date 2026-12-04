"""Network-location signals.

Every signal here is best-effort and side-effect free. When a signal cannot be
read on the current platform it returns an empty result rather than raising, so
a profile that depends on it simply does not match instead of taking the proxy
down.

The parsing of each platform's output is split out into module-level functions
that take text, so they can be tested on any machine.
"""

from __future__ import annotations

import socket
import subprocess
import sys
from pathlib import Path

__all__ = [
    "Signals",
    "LiveSignals",
    "tcp_reachable",
    "resolves",
    "dns_search_domains",
    "default_gateways",
    "suffix_matches",
    "parse_resolv_conf",
    "parse_proc_net_route",
    "parse_scutil_dns",
    "parse_macos_route_get",
]

_RUN_TIMEOUT = 4.0


# ----------------------------------------------------------- primitives


def tcp_reachable(host: str, port: int, timeout: float) -> bool:
    """True when a TCP connection to host:port completes within timeout."""
    try:
        infos = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
    except OSError:
        return False
    for family, socktype, proto, _canon, addr in infos:
        sock = socket.socket(family, socktype, proto)
        try:
            sock.settimeout(timeout)
            sock.connect(addr)
            return True
        except OSError:
            continue
        finally:
            sock.close()
    return False


def resolves(host: str) -> bool:
    """True when the name resolves. Useful for split-horizon DNS detection."""
    try:
        socket.getaddrinfo(host, None, type=socket.SOCK_STREAM)
    except OSError:
        return False
    return True


def suffix_matches(domain: str, suffix: str) -> bool:
    """True when domain equals suffix or sits under it, case-insensitively."""
    d = domain.strip().strip(".").lower()
    s = suffix.strip().strip(".").lower()
    if not d or not s:
        return False
    return d == s or d.endswith("." + s)


# ------------------------------------------------------------- platform


def dns_search_domains() -> tuple[str, ...]:
    """DNS search / connection-specific suffixes for the active interfaces."""
    try:
        if sys.platform == "win32":
            return _windows_dns_suffixes()
        if sys.platform == "darwin":
            return parse_scutil_dns(_run(["scutil", "--dns"]))
        return parse_resolv_conf(_read_text(Path("/etc/resolv.conf")))
    except Exception:
        return ()


def default_gateways() -> tuple[str, ...]:
    """IPv4 default gateways of the active interfaces."""
    try:
        if sys.platform == "win32":
            return _windows_gateways()
        if sys.platform == "darwin":
            return parse_macos_route_get(_run(["route", "-n", "get", "default"]))
        return parse_proc_net_route(_read_text(Path("/proc/net/route")))
    except Exception:
        return ()


# ------------------------------------------------------------- Windows
#
# Read these from the registry rather than parsing `ipconfig /all`: the field
# labels in ipconfig output are localised, so parsing them breaks on any
# non-English Windows.


def _windows_interface_values(keys: tuple[str, ...]) -> tuple[str, ...]:
    import winreg

    path = r"SYSTEM\CurrentControlSet\Services\Tcpip\Parameters\Interfaces"
    found: list[str] = []
    try:
        root = winreg.OpenKey(winreg.HKEY_LOCAL_MACHINE, path)
    except OSError:
        return ()
    with root:
        index = 0
        while True:
            try:
                name = winreg.EnumKey(root, index)
            except OSError:
                break
            index += 1
            try:
                with winreg.OpenKey(root, name) as iface:
                    for key in keys:
                        try:
                            value, _kind = winreg.QueryValueEx(iface, key)
                        except OSError:
                            continue
                        if isinstance(value, str):
                            if value.strip():
                                found.append(value.strip())
                        elif isinstance(value, (list, tuple)):
                            found.extend(
                                str(v).strip() for v in value if str(v).strip()
                            )
            except OSError:
                continue
    return _dedupe(found)


def _windows_dns_suffixes() -> tuple[str, ...]:
    return _windows_interface_values(("DhcpDomain", "Domain"))


def _windows_gateways() -> tuple[str, ...]:
    values = _windows_interface_values(("DhcpDefaultGateway", "DefaultGateway"))
    return tuple(v for v in values if v and v != "0.0.0.0")


# --------------------------------------------------------- Linux / macOS


def parse_resolv_conf(text: str) -> tuple[str, ...]:
    """Pull `search` and `domain` entries out of resolv.conf text."""
    out: list[str] = []
    for line in text.splitlines():
        line = line.split("#", 1)[0].split(";", 1)[0].strip()
        if not line:
            continue
        head, _, rest = line.partition(" ")
        if head.lower() in ("search", "domain"):
            out.extend(part for part in rest.split() if part)
    return _dedupe(out)


def parse_proc_net_route(text: str) -> tuple[str, ...]:
    """Pull IPv4 default gateways out of /proc/net/route text.

    The Gateway column holds the address as little-endian hex, so 0101A8C0 is
    192.168.1.1.
    """
    out: list[str] = []
    for line in text.splitlines()[1:]:
        fields = line.split()
        if len(fields) < 3:
            continue
        destination, gateway = fields[1], fields[2]
        if destination != "00000000":
            continue
        try:
            raw = int(gateway, 16)
        except ValueError:
            continue
        if raw == 0:
            continue
        octets = [(raw >> shift) & 0xFF for shift in (0, 8, 16, 24)]
        out.append(".".join(str(o) for o in octets))
    return _dedupe(out)


def parse_scutil_dns(text: str) -> tuple[str, ...]:
    """Pull `search domain[n] : value` entries out of `scutil --dns` output."""
    out: list[str] = []
    for line in text.splitlines():
        stripped = line.strip()
        if not stripped.startswith(("search domain[", "domain ")):
            continue
        _, _, value = stripped.partition(":")
        value = value.strip()
        if value:
            out.append(value)
    return _dedupe(out)


def parse_macos_route_get(text: str) -> tuple[str, ...]:
    """Pull the gateway out of `route -n get default` output."""
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("gateway:"):
            value = stripped.partition(":")[2].strip()
            if value:
                return (value,)
    return ()


# ----------------------------------------------------------------- misc


def _dedupe(values: list[str]) -> tuple[str, ...]:
    """Drop case-insensitive duplicates, keeping the first spelling of each."""
    out: list[str] = []
    seen: set[str] = set()
    for value in values:
        key = value.lower()
        if key not in seen:
            seen.add(key)
            out.append(value)
    return tuple(out)


def _read_text(path: Path) -> str:
    try:
        return path.read_text(encoding="utf-8", errors="replace")
    except OSError:
        return ""


def _run(command: list[str]) -> str:
    try:
        completed = subprocess.run(
            command,
            capture_output=True,
            text=True,
            timeout=_RUN_TIMEOUT,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return ""
    return completed.stdout or ""


# ------------------------------------------------------------ interface


class Signals:
    """The signal surface the router depends on. Subclass this in tests."""

    def tcp_reachable(self, host: str, port: int, timeout: float) -> bool:
        raise NotImplementedError

    def resolves(self, host: str) -> bool:
        raise NotImplementedError

    def dns_search_domains(self) -> tuple[str, ...]:
        raise NotImplementedError

    def default_gateways(self) -> tuple[str, ...]:
        raise NotImplementedError


class LiveSignals(Signals):
    """Signals read from the machine proxyhop is running on."""

    def tcp_reachable(self, host: str, port: int, timeout: float) -> bool:
        return tcp_reachable(host, port, timeout)

    def resolves(self, host: str) -> bool:
        return resolves(host)

    def dns_search_domains(self) -> tuple[str, ...]:
        return dns_search_domains()

    def default_gateways(self) -> tuple[str, ...]:
        return default_gateways()
