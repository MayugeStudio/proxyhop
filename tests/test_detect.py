import socket
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from proxyhop.detect import (  # noqa: E402
    default_gateways,
    dns_search_domains,
    parse_macos_route_get,
    parse_proc_net_route,
    parse_resolv_conf,
    parse_scutil_dns,
    suffix_matches,
    tcp_reachable,
)


class SuffixMatchTests(unittest.TestCase):
    def test_exact_match(self):
        self.assertTrue(suffix_matches("example.ac.jp", "example.ac.jp"))

    def test_subdomain_matches(self):
        self.assertTrue(suffix_matches("eng.example.ac.jp", "example.ac.jp"))

    def test_case_and_trailing_dots_are_ignored(self):
        self.assertTrue(suffix_matches("ENG.Example.AC.JP.", ".example.ac.jp"))

    def test_partial_label_does_not_match(self):
        self.assertFalse(suffix_matches("notexample.ac.jp", "example.ac.jp"))

    def test_parent_does_not_match_child(self):
        self.assertFalse(suffix_matches("ac.jp", "example.ac.jp"))

    def test_empty_never_matches(self):
        self.assertFalse(suffix_matches("", "example.ac.jp"))
        self.assertFalse(suffix_matches("example.ac.jp", ""))


class ResolvConfTests(unittest.TestCase):
    def test_search_and_domain_are_both_read(self):
        text = """
# a comment
domain corp.example
search eng.corp.example corp.example
nameserver 10.0.0.1
"""
        self.assertEqual(
            parse_resolv_conf(text),
            ("corp.example", "eng.corp.example"),
        )

    def test_inline_comments_are_stripped(self):
        self.assertEqual(
            parse_resolv_conf("search lab.example # the lab"), ("lab.example",)
        )

    def test_empty_file(self):
        self.assertEqual(parse_resolv_conf(""), ())


class ProcNetRouteTests(unittest.TestCase):
    def test_default_gateway_is_decoded_from_little_endian_hex(self):
        text = (
            "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"
            "wlan0\t00000000\t0101A8C0\t0003\t0\t0\t600\t00000000\t0\t0\t0\n"
            "wlan0\t0001A8C0\t00000000\t0001\t0\t0\t600\t00FFFFFF\t0\t0\t0\n"
        )
        self.assertEqual(parse_proc_net_route(text), ("192.168.1.1",))

    def test_rows_without_a_gateway_are_skipped(self):
        text = (
            "Iface\tDestination\tGateway\n"
            "eth0\t00000000\t00000000\n"
        )
        self.assertEqual(parse_proc_net_route(text), ())

    def test_garbage_is_ignored(self):
        self.assertEqual(parse_proc_net_route("header\nnot a route\n"), ())


class ScutilTests(unittest.TestCase):
    def test_search_domains_are_read(self):
        text = """
DNS configuration

resolver #1
  nameserver[0] : 10.0.0.1
  search domain[0] : corp.example
  search domain[1] : eng.corp.example
"""
        self.assertEqual(parse_scutil_dns(text), ("corp.example", "eng.corp.example"))

    def test_duplicates_are_collapsed(self):
        text = (
            "  search domain[0] : corp.example\n"
            "  search domain[0] : CORP.EXAMPLE\n"
        )
        self.assertEqual(parse_scutil_dns(text), ("corp.example",))


class MacosRouteTests(unittest.TestCase):
    def test_gateway_line_is_read(self):
        text = """
   route to: default
destination: default
       mask: default
    gateway: 192.168.0.1
  interface: en0
"""
        self.assertEqual(parse_macos_route_get(text), ("192.168.0.1",))

    def test_no_gateway_line(self):
        self.assertEqual(parse_macos_route_get("route to: default\n"), ())


class LivePrimitiveTests(unittest.TestCase):
    """These touch the real machine but assert only things that always hold."""

    def test_tcp_reachable_finds_a_listening_socket(self):
        listener = socket.socket()
        self.addCleanup(listener.close)
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        port = listener.getsockname()[1]
        self.assertTrue(tcp_reachable("127.0.0.1", port, 2.0))

    def test_tcp_reachable_is_false_for_a_closed_port(self):
        probe = socket.socket()
        probe.bind(("127.0.0.1", 0))
        port = probe.getsockname()[1]
        probe.close()
        self.assertFalse(tcp_reachable("127.0.0.1", port, 1.0))

    def test_tcp_reachable_is_false_for_an_unresolvable_name(self):
        self.assertFalse(
            tcp_reachable("proxyhop-does-not-exist.invalid", 8080, 1.0)
        )

    def test_platform_signals_return_tuples_without_raising(self):
        self.assertIsInstance(dns_search_domains(), tuple)
        self.assertIsInstance(default_gateways(), tuple)


if __name__ == "__main__":
    unittest.main()
