"""Choosing an upstream.

The router answers one question — "for this hostname, right now, do I go through
a proxy or straight out?" — and keeps the answer around for a few seconds so a
burst of connections does not re-probe the network each time.

Two things invalidate a cached answer: the TTL expiring, and a connection
through the chosen upstream failing. The second is what makes moving between
networks painless: the first connection after you unplug fails, the upstream is
put in a cooldown, and everything after that re-decides without it.
"""

from __future__ import annotations

import fnmatch
import threading
import time
from dataclasses import dataclass, field

from .config import DIRECT_UPSTREAM, Config, Profile, Upstream
from .detect import LiveSignals, Signals, suffix_matches


@dataclass(frozen=True)
class Decision:
    """Which profile won, and why."""

    profile: str
    upstream: Upstream
    reason: str
    at: float

    @property
    def is_direct(self) -> bool:
        return self.upstream.is_direct

    def describe(self) -> str:
        return f"{self.profile} -> {self.upstream.label} ({self.reason})"


@dataclass
class _ProbeReport:
    """What each profile's conditions evaluated to, for `proxyhop probe`."""

    profile: str
    upstream: str
    checks: list[tuple[str, bool]] = field(default_factory=list)
    selected: bool = False
    cooling_down: bool = False

    @property
    def matched(self) -> bool:
        return all(ok for _label, ok in self.checks)


DIRECT_DECISION_REASON = "no profile matched"


class Router:
    def __init__(
        self,
        config: Config,
        *,
        signals: Signals | None = None,
        clock=time.monotonic,
    ) -> None:
        self._config = config
        self._signals = signals or LiveSignals()
        self._clock = clock
        self._lock = threading.Lock()
        self._decision: Decision | None = None
        self._cooldowns: dict[str, float] = {}

    # ------------------------------------------------------------ public

    @property
    def config(self) -> Config:
        return self._config

    def decide(self, *, force: bool = False) -> Decision:
        """The current upstream choice, re-evaluated when the cache is stale."""
        with self._lock:
            now = self._clock()
            cached = self._decision
            if (
                not force
                and cached is not None
                and now - cached.at < self._config.decision_ttl
            ):
                return cached
            decision = self._evaluate(now)
            self._decision = decision
            return decision

    def upstream_for_host(self, host: str) -> tuple[Upstream, str]:
        """The upstream to use for one hostname, honouring the routing lists."""
        if self._matches_any(host, self._config.direct_hosts):
            return DIRECT_UPSTREAM, "routing.direct_hosts"
        decision = self.decide()
        if decision.is_direct and self._matches_any(host, self._config.upstream_hosts):
            forced = self._first_upstream_profile()
            if forced is not None:
                return forced.upstream, "routing.upstream_hosts"
        return decision.upstream, decision.profile

    def report_failure(self, upstream: Upstream) -> None:
        """Put an upstream in cooldown after a connection through it failed."""
        if upstream.is_direct:
            return
        with self._lock:
            now = self._clock()
            for profile in self._config.profiles:
                if profile.upstream == upstream:
                    self._cooldowns[profile.name] = now + self._config.failure_cooldown
            self._decision = None

    def invalidate(self) -> None:
        with self._lock:
            self._decision = None

    def snapshot(self) -> dict[str, object]:
        """A JSON-friendly view of the current state, for `proxyhop status`."""
        decision = self.decide()
        with self._lock:
            now = self._clock()
            cooling = {
                name: round(until - now, 1)
                for name, until in self._cooldowns.items()
                if until > now
            }
        return {
            "listen": self._config.listen_label,
            "profile": decision.profile,
            "upstream": decision.upstream.label,
            "reason": decision.reason,
            "age_seconds": round(self._clock() - decision.at, 1),
            "decision_ttl": self._config.decision_ttl,
            "cooling_down": cooling,
            "profiles": [p.name for p in self._config.profiles],
            "config": str(self._config.source) if self._config.source else None,
        }

    def probe(self) -> list[_ProbeReport]:
        """Evaluate every profile and report each condition. Never cached."""
        reports: list[_ProbeReport] = []
        now = self._clock()
        with self._lock:
            cooldowns = dict(self._cooldowns)
        chosen = False
        for profile in self._config.profiles:
            report = _ProbeReport(profile=profile.name, upstream=profile.upstream.label)
            report.cooling_down = cooldowns.get(profile.name, 0.0) > now
            for label, ok in self._checks(profile):
                report.checks.append((label, ok))
            if not chosen and report.matched and not report.cooling_down:
                report.selected = True
                chosen = True
            reports.append(report)
        return reports

    # ----------------------------------------------------------- private

    def _evaluate(self, now: float) -> Decision:
        for profile in self._config.profiles:
            until = self._cooldowns.get(profile.name)
            if until is not None:
                if until > now:
                    continue
                del self._cooldowns[profile.name]
            checks = list(self._checks(profile))
            if all(ok for _label, ok in checks):
                reason = ", ".join(label for label, _ok in checks) or "unconditional"
                return Decision(
                    profile=profile.name,
                    upstream=profile.upstream,
                    reason=reason,
                    at=now,
                )
        return Decision(
            profile="direct",
            upstream=DIRECT_UPSTREAM,
            reason=DIRECT_DECISION_REASON,
            at=now,
        )

    def _checks(self, profile: Profile):
        """Yield (label, passed) for each condition on a profile, lazily."""
        for host in profile.resolves:
            yield f"{host} resolves", self._signals.resolves(host)
        if profile.dns_suffixes:
            domains = self._signals.dns_search_domains()
            hit = next(
                (
                    f"{domain} under {suffix}"
                    for suffix in profile.dns_suffixes
                    for domain in domains
                    if suffix_matches(domain, suffix)
                ),
                None,
            )
            yield (
                hit or f"no DNS search domain under {'/'.join(profile.dns_suffixes)}",
                hit is not None,
            )
        if profile.gateways:
            gateways = self._signals.default_gateways()
            hit = next(
                (
                    f"gateway {gateway}"
                    for gateway in gateways
                    if gateway in profile.gateways
                ),
                None,
            )
            yield (
                hit or f"gateway not in {'/'.join(profile.gateways)}",
                hit is not None,
            )
        if profile.probe and not profile.is_direct:
            upstream = profile.upstream
            assert upstream.host is not None and upstream.port is not None
            ok = self._signals.tcp_reachable(
                upstream.host, upstream.port, self._config.probe_timeout
            )
            yield (
                f"{upstream.label} {'answered' if ok else 'did not answer'}",
                ok,
            )

    def _first_upstream_profile(self) -> Profile | None:
        for profile in self._config.profiles:
            if not profile.is_direct:
                return profile
        return None

    @staticmethod
    def _matches_any(host: str, patterns: tuple[str, ...]) -> bool:
        target = host.strip().strip(".").lower()
        if not target:
            return False
        for pattern in patterns:
            candidate = pattern.strip().lower()
            if not candidate:
                continue
            if candidate.startswith("."):
                if suffix_matches(target, candidate):
                    return True
                continue
            if fnmatch.fnmatch(target, candidate):
                return True
        return False
