"""Command line entry points."""

from __future__ import annotations

import argparse
import json
import logging
import socket
import sys
from pathlib import Path

from . import __version__
from .config import (
    Config,
    ConfigError,
    default_config_path,
    discover_config_path,
    load_config,
    parse_listen,
)
from .router import Router
from .server import ProxyServer, read_head

EXAMPLE_CONFIG = """\
# proxyhop configuration
#
# Profiles are tried in order. The first one whose conditions all hold wins.
# If none do, proxyhop connects directly.

listen = "127.0.0.1:8080"

# A profile with just an upstream is chosen whenever that upstream answers a
# TCP connection, which is the same question as "am I on its network?".
[[profile]]
name = "work"
upstream = "http://proxy.example.com:8080"

# Conditions can be narrowed when a probe alone is ambiguous, for example when
# two sites both run a proxy on the same address.
# [[profile]]
# name = "campus"
# upstream = "http://proxy01.campus.example.ac.jp:8080"
# dns_suffix = ["campus.example.ac.jp"]

# An authenticated upstream. Keep the password out of this file: name an
# environment variable instead.
# [[profile]]
# name = "corp"
# upstream = "http://alice@proxy.corp.example:3128"
# upstream_password_env = "PROXYHOP_CORP_PASSWORD"

[routing]
# Never send these through a proxy, wherever you are.
direct_hosts = ["localhost", "127.0.0.1", "::1", "*.local", "*.internal.example"]
"""


def main(argv: list[str] | None = None) -> int:
    parser = _build_parser()
    args = parser.parse_args(argv)
    if args.command is None:
        parser.print_help()
        return 2
    try:
        return args.handler(args)
    except ConfigError as exc:
        print(f"proxyhop: {exc}", file=sys.stderr)
        return 2
    except KeyboardInterrupt:
        return 130


def _build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="proxyhop",
        description="A local proxy that picks the right upstream for where you are.",
    )
    parser.add_argument("--version", action="version", version=f"proxyhop {__version__}")
    sub = parser.add_subparsers(dest="command")

    run = sub.add_parser("run", help="serve the proxy in the foreground")
    _add_config_argument(run)
    run.add_argument("--listen", help="override the listen address, e.g. 127.0.0.1:8080")
    run.add_argument(
        "-v", "--verbose", action="store_true", help="log every connection's route"
    )
    run.add_argument("--quiet", action="store_true", help="log warnings and errors only")
    run.set_defaults(handler=_cmd_run)

    probe = sub.add_parser(
        "probe", help="show which profile would be chosen, and why, without serving"
    )
    _add_config_argument(probe)
    probe.add_argument("--json", action="store_true", help="machine-readable output")
    probe.set_defaults(handler=_cmd_probe)

    status = sub.add_parser("status", help="ask a running proxyhop what it is doing")
    _add_config_argument(status)
    status.add_argument("--listen", help="address of the running proxyhop")
    status.set_defaults(handler=_cmd_status)

    init = sub.add_parser("init", help="write a starter config file")
    _add_config_argument(init)
    init.add_argument("--force", action="store_true", help="overwrite an existing file")
    init.set_defaults(handler=_cmd_init)

    env = sub.add_parser("env", help="print the shell lines that point tools at proxyhop")
    _add_config_argument(env)
    env.add_argument(
        "--shell",
        choices=("auto", "posix", "powershell", "cmd"),
        default="auto",
        help="output flavour (default: auto)",
    )
    env.set_defaults(handler=_cmd_env)

    return parser


def _add_config_argument(parser: argparse.ArgumentParser) -> None:
    parser.add_argument(
        "-c",
        "--config",
        type=Path,
        help="config file to use (default: $PROXYHOP_CONFIG, then the user config dir)",
    )


# -------------------------------------------------------------- commands


def _cmd_run(args: argparse.Namespace) -> int:
    level = logging.INFO
    if args.verbose:
        level = logging.DEBUG
    elif args.quiet:
        level = logging.WARNING
    logging.basicConfig(
        level=level,
        format="%(asctime)s %(levelname)-7s %(message)s",
        datefmt="%H:%M:%S",
    )

    config = _load(args)
    if args.listen:
        host, port = parse_listen(args.listen)
        config = _replace_listen(config, host, port)

    router = Router(config)
    try:
        server = ProxyServer(config, router)
    except OSError as exc:
        print(
            f"proxyhop: cannot listen on {config.listen_label}: {exc}", file=sys.stderr
        )
        return 1

    decision = router.decide()
    log = logging.getLogger("proxyhop")
    log.info("listening on %s", config.listen_label)
    log.info("route now: %s", decision.describe())
    if not config.profiles:
        log.warning(
            "no profiles configured, so everything goes direct;"
            " run 'proxyhop init' to add an upstream"
        )
    with server:
        try:
            server.serve_forever(poll_interval=0.5)
        except KeyboardInterrupt:
            log.info("stopping")
        finally:
            server.shutdown()
    return 0


def _cmd_probe(args: argparse.Namespace) -> int:
    config = _load(args)
    router = Router(config)
    reports = router.probe()
    decision = router.decide(force=True)

    if args.json:
        payload = {
            "config": str(config.source) if config.source else None,
            "chosen": {
                "profile": decision.profile,
                "upstream": decision.upstream.label,
                "reason": decision.reason,
            },
            "profiles": [
                {
                    "name": r.profile,
                    "upstream": r.upstream,
                    "selected": r.selected,
                    "cooling_down": r.cooling_down,
                    "checks": [{"check": c, "passed": ok} for c, ok in r.checks],
                }
                for r in reports
            ],
        }
        print(json.dumps(payload, indent=2))
        return 0

    print(f"config   {config.source or '(none, everything goes direct)'}")
    print(f"listen   {config.listen_label}")
    print()
    if not reports:
        print("no profiles configured")
    for report in reports:
        mark = "->" if report.selected else "  "
        suffix = " [cooling down]" if report.cooling_down else ""
        print(f"{mark} {report.profile}  ({report.upstream}){suffix}")
        for check, ok in report.checks:
            print(f"     {'pass' if ok else 'FAIL'}  {check}")
    print()
    print(f"chosen   {decision.describe()}")
    return 0


def _cmd_status(args: argparse.Namespace) -> int:
    if args.listen:
        host, port = parse_listen(args.listen)
    else:
        config = _load(args)
        host, port = config.listen_host, config.listen_port
    try:
        body = _get_status(host, port)
    except OSError as exc:
        print(
            f"proxyhop: no answer from {host}:{port} ({exc});"
            " is 'proxyhop run' going?",
            file=sys.stderr,
        )
        return 1
    print(body.rstrip())
    return 0


def _cmd_init(args: argparse.Namespace) -> int:
    path = args.config or default_config_path()
    if path.exists() and not args.force:
        print(f"proxyhop: {path} already exists (use --force to overwrite)", file=sys.stderr)
        return 1
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(EXAMPLE_CONFIG, encoding="utf-8")
    print(f"wrote {path}")
    print("edit the upstream address, then run: proxyhop probe")
    return 0


def _cmd_env(args: argparse.Namespace) -> int:
    config = _load(args)
    url = f"http://{config.listen_label}"
    no_proxy = ",".join(config.direct_hosts) or "localhost,127.0.0.1"

    shell = args.shell
    if shell == "auto":
        shell = "powershell" if sys.platform == "win32" else "posix"

    if shell == "posix":
        print(f'export HTTP_PROXY="{url}"')
        print(f'export HTTPS_PROXY="{url}"')
        print(f'export NO_PROXY="{no_proxy}"')
    elif shell == "powershell":
        print(f'$env:HTTP_PROXY = "{url}"')
        print(f'$env:HTTPS_PROXY = "{url}"')
        print(f'$env:NO_PROXY = "{no_proxy}"')
    else:
        print(f"set HTTP_PROXY={url}")
        print(f"set HTTPS_PROXY={url}")
        print(f"set NO_PROXY={no_proxy}")
    return 0


# --------------------------------------------------------------- helpers


def _load(args: argparse.Namespace) -> Config:
    path = args.config or discover_config_path()
    if path is None:
        return Config()
    if not path.is_file():
        raise ConfigError(f"no config file at {path}")
    return load_config(path)


def _replace_listen(config: Config, host: str, port: int) -> Config:
    from dataclasses import replace

    return replace(config, listen_host=host, listen_port=port)


def _get_status(host: str, port: int, timeout: float = 3.0) -> str:
    with socket.create_connection((host, port), timeout=timeout) as sock:
        sock.sendall(
            f"GET /status HTTP/1.1\r\nHost: {host}:{port}\r\nConnection: close\r\n\r\n".encode()
        )
        head, leftover = read_head(sock)
        chunks = [leftover]
        while True:
            chunk = sock.recv(65536)
            if not chunk:
                break
            chunks.append(chunk)
    status_line = head.split(b"\r\n", 1)[0].decode("iso-8859-1", "replace")
    if " 200 " not in status_line:
        raise OSError(f"unexpected response: {status_line}")
    return b"".join(chunks).decode("utf-8", "replace")


if __name__ == "__main__":  # pragma: no cover
    raise SystemExit(main())
