"""Configuration model for proxyhop.

A config file lists *profiles* in priority order. Each profile names an upstream
proxy plus the conditions under which that upstream is the right one to use. The
first profile whose conditions all hold wins; if none do, proxyhop connects
directly.

The design goal is that the common case needs no conditions at all: a profile
with an upstream and nothing else is selected whenever that upstream answers a
TCP connect, which is exactly "am I on the network that has this proxy?".
"""

from __future__ import annotations

import base64
import os
import sys
import tomllib
from dataclasses import dataclass
from pathlib import Path
from typing import Any
from urllib.parse import unquote, urlsplit

DIRECT = "direct"

DEFAULT_LISTEN = "127.0.0.1:3128"
DEFAULT_PROBE_TIMEOUT = 0.8
DEFAULT_CONNECT_TIMEOUT = 10.0
DEFAULT_DECISION_TTL = 30.0
DEFAULT_FAILURE_COOLDOWN = 60.0
DEFAULT_IDLE_TIMEOUT = 300.0

DEFAULT_DIRECT_HOSTS: tuple[str, ...] = (
    "localhost",
    "127.0.0.1",
    "::1",
    "*.local",
    "*.localhost",
)

MAX_HEAD_BYTES = 64 * 1024


class ConfigError(Exception):
    """Raised when a config file cannot be used as written."""


@dataclass(frozen=True)
class Upstream:
    """Where a connection should be handed to.

    ``host is None`` means "no proxy, open the connection yourself".
    """

    host: str | None = None
    port: int | None = None
    username: str | None = None
    password: str | None = None

    @property
    def is_direct(self) -> bool:
        return self.host is None

    @property
    def label(self) -> str:
        if self.is_direct:
            return DIRECT
        return f"{self.host}:{self.port}"

    def proxy_authorization(self) -> str | None:
        """The ``Proxy-Authorization`` header value, or None when unauthenticated."""
        if self.username is None:
            return None
        raw = f"{self.username}:{self.password or ''}".encode()
        return "Basic " + base64.b64encode(raw).decode("ascii")


DIRECT_UPSTREAM = Upstream()


@dataclass(frozen=True)
class Profile:
    """One candidate upstream plus the conditions for choosing it."""

    name: str
    upstream: Upstream
    probe: bool = True
    dns_suffixes: tuple[str, ...] = ()
    gateways: tuple[str, ...] = ()
    resolves: tuple[str, ...] = ()

    @property
    def is_direct(self) -> bool:
        return self.upstream.is_direct

    @property
    def conditions(self) -> tuple[str, ...]:
        """Human-readable list of what this profile tests, for ``proxyhop probe``."""
        out: list[str] = []
        if self.probe and not self.is_direct:
            out.append(f"upstream {self.upstream.label} accepts a connection")
        for suffix in self.dns_suffixes:
            out.append(f"a DNS search domain under {suffix}")
        for gateway in self.gateways:
            out.append(f"default gateway {gateway}")
        for host in self.resolves:
            out.append(f"{host} resolves")
        return tuple(out)


@dataclass(frozen=True)
class Config:
    listen_host: str = "127.0.0.1"
    listen_port: int = 3128
    profiles: tuple[Profile, ...] = ()
    direct_hosts: tuple[str, ...] = DEFAULT_DIRECT_HOSTS
    upstream_hosts: tuple[str, ...] = ()
    probe_timeout: float = DEFAULT_PROBE_TIMEOUT
    connect_timeout: float = DEFAULT_CONNECT_TIMEOUT
    decision_ttl: float = DEFAULT_DECISION_TTL
    failure_cooldown: float = DEFAULT_FAILURE_COOLDOWN
    idle_timeout: float = DEFAULT_IDLE_TIMEOUT
    source: Path | None = None

    @property
    def listen_label(self) -> str:
        return f"{self.listen_host}:{self.listen_port}"


# ---------------------------------------------------------------- parsing


def parse_listen(value: str) -> tuple[str, int]:
    """Parse ``host:port``, ``[v6]:port`` or a bare port."""
    text = str(value).strip()
    if not text:
        raise ConfigError("listen must not be empty")
    if text.isdigit():
        return "127.0.0.1", _port(text)
    if text.startswith("["):
        close = text.find("]")
        if close == -1 or not text[close + 1 :].startswith(":"):
            raise ConfigError(f"listen {value!r} is not host:port")
        return text[1:close], _port(text[close + 2 :])
    host, sep, port = text.rpartition(":")
    if not sep:
        raise ConfigError(f"listen {value!r} is missing a port")
    return (host or "127.0.0.1"), _port(port)


def parse_upstream(value: Any, *, password_env: str | None = None) -> Upstream:
    """Parse an upstream spec.

    Accepts ``"direct"``, ``"http://host:port"``, ``"http://user:pass@host:port"``
    and the bare ``"host:port"`` shorthand.
    """
    if not isinstance(value, str):
        raise ConfigError(f"upstream must be a string, got {type(value).__name__}")
    text = value.strip()
    if not text or text.lower() == DIRECT:
        return DIRECT_UPSTREAM

    spec = text if "://" in text else f"http://{text}"
    parts = urlsplit(spec)
    if parts.scheme not in ("http", "https"):
        raise ConfigError(
            f"upstream {value!r} uses scheme {parts.scheme!r};"
            " only http:// is supported (the tunnel inside it is still TLS)"
        )
    if parts.scheme == "https":
        raise ConfigError(
            f"upstream {value!r}: talking to the proxy itself over TLS is not"
            " supported; use http:// for the proxy address"
        )
    if not parts.hostname:
        raise ConfigError(f"upstream {value!r} has no host")
    if parts.port is None:
        raise ConfigError(f"upstream {value!r} has no port")

    username = unquote(parts.username) if parts.username else None
    password = unquote(parts.password) if parts.password else None
    if password_env:
        from_env = os.environ.get(password_env)
        if from_env is None:
            raise ConfigError(
                f"upstream_password_env names {password_env}, which is not set"
            )
        password = from_env
        if username is None:
            raise ConfigError(
                "upstream_password_env needs a username in the upstream URL"
            )
    return Upstream(
        host=parts.hostname, port=parts.port, username=username, password=password
    )


def _port(value: str) -> int:
    try:
        port = int(value)
    except ValueError:
        raise ConfigError(f"{value!r} is not a port number") from None
    if not 1 <= port <= 65535:
        raise ConfigError(f"port {port} is out of range")
    return port


def _strings(raw: Any, where: str) -> tuple[str, ...]:
    if raw is None:
        return ()
    if isinstance(raw, str):
        raw = [raw]
    if not isinstance(raw, list) or not all(isinstance(x, str) for x in raw):
        raise ConfigError(f"{where} must be a string or a list of strings")
    return tuple(x.strip() for x in raw if x.strip())


def _number(raw: Any, where: str, fallback: float) -> float:
    if raw is None:
        return fallback
    if isinstance(raw, bool) or not isinstance(raw, (int, float)):
        raise ConfigError(f"{where} must be a number")
    if raw <= 0:
        raise ConfigError(f"{where} must be greater than zero")
    return float(raw)


def _profile_from_table(table: dict[str, Any], index: int) -> Profile:
    if not isinstance(table, dict):
        raise ConfigError("each [[profile]] entry must be a table")
    unknown = set(table) - {
        "name",
        "upstream",
        "upstream_password_env",
        "probe",
        "dns_suffix",
        "gateway",
        "resolves",
    }
    if unknown:
        raise ConfigError(
            f"[[profile]] #{index + 1} has unknown keys: {', '.join(sorted(unknown))}"
        )

    name = table.get("name") or f"profile-{index + 1}"
    if not isinstance(name, str):
        raise ConfigError(f"[[profile]] #{index + 1}: name must be a string")
    if "upstream" not in table:
        raise ConfigError(f"[[profile]] {name}: upstream is required")

    password_env = table.get("upstream_password_env")
    if password_env is not None and not isinstance(password_env, str):
        raise ConfigError(f"[[profile]] {name}: upstream_password_env must be a string")
    upstream = parse_upstream(table["upstream"], password_env=password_env)

    probe = table.get("probe")
    if probe is None:
        probe = not upstream.is_direct
    if not isinstance(probe, bool):
        raise ConfigError(f"[[profile]] {name}: probe must be true or false")
    if probe and upstream.is_direct:
        raise ConfigError(
            f"[[profile]] {name}: probe cannot be true for a direct profile;"
            " there is nothing to probe"
        )

    profile = Profile(
        name=name,
        upstream=upstream,
        probe=probe,
        dns_suffixes=_strings(table.get("dns_suffix"), f"[[profile]] {name}: dns_suffix"),
        gateways=_strings(table.get("gateway"), f"[[profile]] {name}: gateway"),
        resolves=_strings(table.get("resolves"), f"[[profile]] {name}: resolves"),
    )
    if not profile.conditions and not profile.is_direct:
        raise ConfigError(
            f"[[profile]] {name}: an upstream profile with probe = false needs at"
            " least one of dns_suffix, gateway or resolves, or it would always win"
        )
    return profile


def config_from_dict(data: dict[str, Any], *, source: Path | None = None) -> Config:
    """Build a Config from already-parsed TOML data."""
    if not isinstance(data, dict):
        raise ConfigError("the config file must be a TOML table")

    unknown = set(data) - {
        "listen",
        "probe_timeout",
        "connect_timeout",
        "decision_ttl",
        "failure_cooldown",
        "idle_timeout",
        "profile",
        "routing",
    }
    if unknown:
        raise ConfigError(f"unknown top-level keys: {', '.join(sorted(unknown))}")

    listen_host, listen_port = parse_listen(data.get("listen", DEFAULT_LISTEN))

    raw_profiles = data.get("profile", [])
    if isinstance(raw_profiles, dict):
        raw_profiles = [raw_profiles]
    if not isinstance(raw_profiles, list):
        raise ConfigError("profile must be a list of [[profile]] tables")
    profiles = tuple(
        _profile_from_table(table, i) for i, table in enumerate(raw_profiles)
    )

    names = [p.name for p in profiles]
    duplicates = {n for n in names if names.count(n) > 1}
    if duplicates:
        raise ConfigError(f"duplicate profile names: {', '.join(sorted(duplicates))}")

    routing = data.get("routing", {})
    if not isinstance(routing, dict):
        raise ConfigError("routing must be a table")
    routing_unknown = set(routing) - {"direct_hosts", "upstream_hosts"}
    if routing_unknown:
        raise ConfigError(
            f"unknown keys in [routing]: {', '.join(sorted(routing_unknown))}"
        )
    direct_hosts = _strings(routing.get("direct_hosts"), "routing.direct_hosts")
    if "direct_hosts" not in routing:
        direct_hosts = DEFAULT_DIRECT_HOSTS

    return Config(
        listen_host=listen_host,
        listen_port=listen_port,
        profiles=profiles,
        direct_hosts=direct_hosts,
        upstream_hosts=_strings(routing.get("upstream_hosts"), "routing.upstream_hosts"),
        probe_timeout=_number(data.get("probe_timeout"), "probe_timeout", DEFAULT_PROBE_TIMEOUT),
        connect_timeout=_number(
            data.get("connect_timeout"), "connect_timeout", DEFAULT_CONNECT_TIMEOUT
        ),
        decision_ttl=_number(data.get("decision_ttl"), "decision_ttl", DEFAULT_DECISION_TTL),
        failure_cooldown=_number(
            data.get("failure_cooldown"), "failure_cooldown", DEFAULT_FAILURE_COOLDOWN
        ),
        idle_timeout=_number(data.get("idle_timeout"), "idle_timeout", DEFAULT_IDLE_TIMEOUT),
        source=source,
    )


def load_config(path: Path) -> Config:
    try:
        raw = path.read_bytes()
    except OSError as exc:
        raise ConfigError(f"cannot read {path}: {exc}") from exc
    try:
        # utf-8-sig, not utf-8: Windows PowerShell's Set-Content writes UTF-8
        # with a BOM, and tomllib rejects the BOM as a syntax error.
        data = tomllib.loads(raw.decode("utf-8-sig"))
    except UnicodeDecodeError as exc:
        raise ConfigError(f"{path} is not valid UTF-8: {exc}") from exc
    except tomllib.TOMLDecodeError as exc:
        raise ConfigError(f"{path} is not valid TOML: {exc}") from exc
    return config_from_dict(data, source=path)


# ------------------------------------------------------------- locations


def default_config_dir() -> Path:
    """Where proxyhop keeps its config when no path is given."""
    if sys.platform == "win32":
        base = os.environ.get("APPDATA")
        if base:
            return Path(base) / "proxyhop"
        return Path.home() / "AppData" / "Roaming" / "proxyhop"
    if sys.platform == "darwin":
        return Path.home() / "Library" / "Application Support" / "proxyhop"
    base = os.environ.get("XDG_CONFIG_HOME")
    root = Path(base) if base else Path.home() / ".config"
    return root / "proxyhop"


def default_config_path() -> Path:
    return default_config_dir() / "proxyhop.toml"


def discover_config_path() -> Path | None:
    """The config file proxyhop would use, or None when there is none."""
    override = os.environ.get("PROXYHOP_CONFIG")
    if override:
        return Path(override)
    candidate = default_config_path()
    return candidate if candidate.is_file() else None
