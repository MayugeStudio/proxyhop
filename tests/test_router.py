import sys
import tomllib
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from proxyhop.config import config_from_dict  # noqa: E402
from proxyhop.detect import Signals  # noqa: E402
from proxyhop.router import Router  # noqa: E402


class FakeSignals(Signals):
    def __init__(self, *, reachable=(), resolvable=(), domains=(), gateways=()):
        self.reachable = set(reachable)
        self.resolvable = set(resolvable)
        self.domains = tuple(domains)
        self.gateways = tuple(gateways)
        self.probe_calls = 0

    def tcp_reachable(self, host, port, timeout):
        self.probe_calls += 1
        return (host, port) in self.reachable

    def resolves(self, host):
        return host in self.resolvable

    def dns_search_domains(self):
        return self.domains

    def default_gateways(self):
        return self.gateways


class FakeClock:
    def __init__(self):
        self.now = 1000.0

    def __call__(self):
        return self.now

    def advance(self, seconds):
        self.now += seconds


TWO_PROXIES = """
[[profile]]
name = "hq"
upstream = "http://hq.example:3128"

[[profile]]
name = "branch"
upstream = "http://branch.example:8080"
"""


def router(text, signals, clock=None):
    config = config_from_dict(tomllib.loads(text))
    return Router(config, signals=signals, clock=clock or FakeClock())


class SelectionTests(unittest.TestCase):
    def test_the_reachable_upstream_wins(self):
        signals = FakeSignals(reachable={("branch.example", 8080)})
        decision = router(TWO_PROXIES, signals).decide()
        self.assertEqual(decision.profile, "branch")
        self.assertEqual(decision.upstream.label, "branch.example:8080")

    def test_first_match_wins_when_both_are_reachable(self):
        signals = FakeSignals(
            reachable={("hq.example", 3128), ("branch.example", 8080)}
        )
        self.assertEqual(router(TWO_PROXIES, signals).decide().profile, "hq")

    def test_nothing_reachable_means_direct(self):
        decision = router(TWO_PROXIES, FakeSignals()).decide()
        self.assertTrue(decision.is_direct)
        self.assertEqual(decision.profile, "direct")

    def test_no_profiles_means_direct(self):
        self.assertTrue(router("", FakeSignals()).decide().is_direct)

    def test_dns_suffix_must_also_match(self):
        text = """
        [[profile]]
        name = "campus"
        upstream = "http://proxy.example.ac.jp:8080"
        dns_suffix = ["example.ac.jp"]
        """
        reachable = {("proxy.example.ac.jp", 8080)}
        off_campus = router(text, FakeSignals(reachable=reachable, domains=("home.arpa",)))
        self.assertTrue(off_campus.decide().is_direct)

        on_campus = router(
            text, FakeSignals(reachable=reachable, domains=("eng.example.ac.jp",))
        )
        self.assertEqual(on_campus.decide().profile, "campus")

    def test_gateway_condition(self):
        text = """
        [[profile]]
        name = "home"
        upstream = "direct"
        gateway = ["192.168.1.1"]

        [[profile]]
        name = "work"
        upstream = "http://proxy.example:8080"
        """
        signals = FakeSignals(
            reachable={("proxy.example", 8080)}, gateways=("192.168.1.1",)
        )
        decision = router(text, signals).decide()
        self.assertEqual(decision.profile, "home")
        self.assertTrue(decision.is_direct)
        self.assertEqual(
            signals.probe_calls, 0, "a matching earlier profile should short-circuit"
        )

    def test_resolves_condition(self):
        text = """
        [[profile]]
        name = "vpn"
        upstream = "http://proxy.example:8080"
        resolves = ["intranet.example"]
        """
        reachable = {("proxy.example", 8080)}
        self.assertTrue(router(text, FakeSignals(reachable=reachable)).decide().is_direct)
        with_vpn = FakeSignals(reachable=reachable, resolvable={"intranet.example"})
        self.assertEqual(router(text, with_vpn).decide().profile, "vpn")


class CacheTests(unittest.TestCase):
    def test_the_decision_is_cached_for_the_ttl(self):
        signals = FakeSignals(reachable={("hq.example", 3128)})
        clock = FakeClock()
        r = router("decision_ttl = 30\n" + TWO_PROXIES, signals, clock)
        r.decide()
        first = signals.probe_calls
        r.decide()
        self.assertEqual(signals.probe_calls, first, "within the TTL, no re-probe")

        clock.advance(31)
        r.decide()
        self.assertGreater(signals.probe_calls, first, "past the TTL, probe again")

    def test_force_bypasses_the_cache(self):
        signals = FakeSignals(reachable={("hq.example", 3128)})
        r = router(TWO_PROXIES, signals)
        r.decide()
        before = signals.probe_calls
        r.decide(force=True)
        self.assertGreater(signals.probe_calls, before)

    def test_the_network_changing_under_a_cached_decision(self):
        signals = FakeSignals(reachable={("hq.example", 3128)})
        clock = FakeClock()
        r = router("decision_ttl = 5\n" + TWO_PROXIES, signals, clock)
        self.assertEqual(r.decide().profile, "hq")

        signals.reachable.clear()
        clock.advance(6)
        self.assertTrue(r.decide().is_direct)


class FailoverTests(unittest.TestCase):
    def test_a_failure_cools_the_upstream_down_and_falls_through(self):
        signals = FakeSignals(
            reachable={("hq.example", 3128), ("branch.example", 8080)}
        )
        clock = FakeClock()
        r = router("failure_cooldown = 60\n" + TWO_PROXIES, signals, clock)

        first = r.decide()
        self.assertEqual(first.profile, "hq")

        r.report_failure(first.upstream)
        self.assertEqual(
            r.decide().profile, "branch", "the next profile takes over immediately"
        )

    def test_cooling_down_every_upstream_leaves_direct(self):
        signals = FakeSignals(
            reachable={("hq.example", 3128), ("branch.example", 8080)}
        )
        r = router(TWO_PROXIES, signals)
        r.report_failure(r.decide().upstream)
        r.report_failure(r.decide().upstream)
        self.assertTrue(r.decide().is_direct)

    def test_the_cooldown_expires(self):
        signals = FakeSignals(reachable={("hq.example", 3128)})
        clock = FakeClock()
        r = router("failure_cooldown = 60\n" + TWO_PROXIES, signals, clock)
        r.report_failure(r.decide().upstream)
        self.assertTrue(r.decide().is_direct)

        clock.advance(61)
        self.assertEqual(r.decide().profile, "hq")

    def test_reporting_a_direct_failure_changes_nothing(self):
        r = router(TWO_PROXIES, FakeSignals())
        decision = r.decide()
        r.report_failure(decision.upstream)
        self.assertTrue(r.decide().is_direct)


class HostRoutingTests(unittest.TestCase):
    CONFIG = """
    [[profile]]
    name = "work"
    upstream = "http://proxy.example:8080"

    [routing]
    direct_hosts = ["localhost", "*.internal.example", ".corp.example"]
    """

    def setUp(self):
        self.signals = FakeSignals(reachable={("proxy.example", 8080)})
        self.router = router(self.CONFIG, self.signals)

    def test_ordinary_host_goes_through_the_proxy(self):
        upstream, _why = self.router.upstream_for_host("example.com")
        self.assertEqual(upstream.label, "proxy.example:8080")

    def test_exact_direct_host(self):
        upstream, why = self.router.upstream_for_host("localhost")
        self.assertTrue(upstream.is_direct)
        self.assertEqual(why, "routing.direct_hosts")

    def test_glob_direct_host(self):
        upstream, _why = self.router.upstream_for_host("db.internal.example")
        self.assertTrue(upstream.is_direct)

    def test_glob_does_not_match_the_bare_domain(self):
        upstream, _why = self.router.upstream_for_host("internal.example")
        self.assertEqual(upstream.label, "proxy.example:8080")

    def test_leading_dot_matches_the_domain_and_its_children(self):
        self.assertTrue(self.router.upstream_for_host("corp.example")[0].is_direct)
        self.assertTrue(self.router.upstream_for_host("a.corp.example")[0].is_direct)

    def test_case_is_ignored(self):
        self.assertTrue(self.router.upstream_for_host("LOCALHOST")[0].is_direct)

    def test_upstream_hosts_forces_a_proxy_while_direct(self):
        text = """
        [[profile]]
        name = "work"
        upstream = "http://proxy.example:8080"

        [routing]
        upstream_hosts = ["api.vendor.example"]
        """
        # Nothing is reachable, so the decision is direct...
        r = router(text, FakeSignals())
        self.assertTrue(r.decide().is_direct)
        # ...but this one host is pinned to the proxy anyway.
        upstream, why = r.upstream_for_host("api.vendor.example")
        self.assertEqual(upstream.label, "proxy.example:8080")
        self.assertEqual(why, "routing.upstream_hosts")
        self.assertTrue(r.upstream_for_host("example.com")[0].is_direct)


class SnapshotTests(unittest.TestCase):
    def test_snapshot_is_json_friendly(self):
        import json

        signals = FakeSignals(reachable={("hq.example", 3128)})
        snapshot = router(TWO_PROXIES, signals).snapshot()
        json.dumps(snapshot)
        self.assertEqual(snapshot["profile"], "hq")
        self.assertEqual(snapshot["upstream"], "hq.example:3128")
        self.assertEqual(snapshot["profiles"], ["hq", "branch"])

    def test_probe_reports_every_profile(self):
        signals = FakeSignals(reachable={("branch.example", 8080)})
        reports = router(TWO_PROXIES, signals).probe()
        self.assertEqual([r.profile for r in reports], ["hq", "branch"])
        self.assertFalse(reports[0].matched)
        self.assertTrue(reports[1].matched)
        self.assertTrue(reports[1].selected)
        self.assertFalse(reports[0].selected)


if __name__ == "__main__":
    unittest.main()
