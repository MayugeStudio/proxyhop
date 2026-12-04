import os
import shutil
import sys
import tempfile
import tomllib
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from proxyhop.config import (  # noqa: E402
    DEFAULT_DIRECT_HOSTS,
    ConfigError,
    config_from_dict,
    load_config,
    parse_listen,
    parse_upstream,
)


def load(text: str):
    return config_from_dict(tomllib.loads(text))


class ParseListenTests(unittest.TestCase):
    def test_host_and_port(self):
        self.assertEqual(parse_listen("127.0.0.1:8080"), ("127.0.0.1", 8080))

    def test_bare_port_defaults_to_loopback(self):
        self.assertEqual(parse_listen("3128"), ("127.0.0.1", 3128))

    def test_ipv6_in_brackets(self):
        self.assertEqual(parse_listen("[::1]:8080"), ("::1", 8080))

    def test_missing_port_is_an_error(self):
        with self.assertRaises(ConfigError):
            parse_listen("127.0.0.1")

    def test_out_of_range_port(self):
        with self.assertRaises(ConfigError):
            parse_listen("127.0.0.1:70000")


class ParseUpstreamTests(unittest.TestCase):
    def test_direct(self):
        self.assertTrue(parse_upstream("direct").is_direct)

    def test_empty_is_direct(self):
        self.assertTrue(parse_upstream("").is_direct)

    def test_url(self):
        upstream = parse_upstream("http://proxy.example.com:8080")
        self.assertEqual(upstream.host, "proxy.example.com")
        self.assertEqual(upstream.port, 8080)
        self.assertIsNone(upstream.proxy_authorization())

    def test_bare_host_port_shorthand(self):
        upstream = parse_upstream("proxy.example.com:3128")
        self.assertEqual((upstream.host, upstream.port), ("proxy.example.com", 3128))

    def test_credentials_in_url_become_basic_auth(self):
        upstream = parse_upstream("http://alice:s3cret@proxy.example.com:8080")
        # base64("alice:s3cret")
        self.assertEqual(upstream.proxy_authorization(), "Basic YWxpY2U6czNjcmV0")

    def test_percent_encoded_credentials_are_decoded(self):
        upstream = parse_upstream("http://alice:p%40ss@proxy.example.com:8080")
        self.assertEqual(upstream.password, "p@ss")

    def test_password_from_environment(self):
        os.environ["PROXYHOP_TEST_PASSWORD"] = "fromenv"
        self.addCleanup(os.environ.pop, "PROXYHOP_TEST_PASSWORD", None)
        upstream = parse_upstream(
            "http://alice@proxy.example.com:8080",
            password_env="PROXYHOP_TEST_PASSWORD",
        )
        self.assertEqual(upstream.password, "fromenv")

    def test_missing_environment_password_is_an_error(self):
        os.environ.pop("PROXYHOP_ABSENT", None)
        with self.assertRaises(ConfigError):
            parse_upstream(
                "http://alice@proxy.example.com:8080", password_env="PROXYHOP_ABSENT"
            )

    def test_password_env_without_username_is_an_error(self):
        os.environ["PROXYHOP_TEST_PASSWORD"] = "x"
        self.addCleanup(os.environ.pop, "PROXYHOP_TEST_PASSWORD", None)
        with self.assertRaises(ConfigError):
            parse_upstream(
                "http://proxy.example.com:8080", password_env="PROXYHOP_TEST_PASSWORD"
            )

    def test_missing_port_is_an_error(self):
        with self.assertRaises(ConfigError):
            parse_upstream("http://proxy.example.com")

    def test_https_upstream_is_rejected_with_an_explanation(self):
        with self.assertRaisesRegex(ConfigError, "http://"):
            parse_upstream("https://proxy.example.com:8080")

    def test_socks_is_rejected(self):
        with self.assertRaises(ConfigError):
            parse_upstream("socks5://proxy.example.com:1080")


class ConfigTests(unittest.TestCase):
    def test_minimal_config(self):
        config = load(
            """
            [[profile]]
            name = "work"
            upstream = "http://proxy.example.com:8080"
            """
        )
        self.assertEqual(config.listen_host, "127.0.0.1")
        self.assertEqual(config.listen_port, 3128)
        self.assertEqual(len(config.profiles), 1)
        profile = config.profiles[0]
        self.assertEqual(profile.name, "work")
        self.assertTrue(profile.probe, "an upstream profile probes by default")
        self.assertEqual(config.direct_hosts, DEFAULT_DIRECT_HOSTS)

    def test_empty_config_is_valid_and_means_direct(self):
        config = config_from_dict({})
        self.assertEqual(config.profiles, ())

    def test_direct_profile_does_not_probe(self):
        config = load(
            """
            [[profile]]
            name = "home"
            upstream = "direct"
            gateway = ["192.168.1.1"]
            """
        )
        self.assertFalse(config.profiles[0].probe)

    def test_probe_on_a_direct_profile_is_an_error(self):
        with self.assertRaisesRegex(ConfigError, "nothing to probe"):
            load(
                """
                [[profile]]
                upstream = "direct"
                probe = true
                """
            )

    def test_unconditional_upstream_profile_is_an_error(self):
        with self.assertRaisesRegex(ConfigError, "at least one of"):
            load(
                """
                [[profile]]
                name = "always"
                upstream = "http://proxy.example.com:8080"
                probe = false
                """
            )

    def test_conditions_are_collected(self):
        config = load(
            """
            [[profile]]
            name = "campus"
            upstream = "http://proxy.example.ac.jp:8080"
            dns_suffix = "example.ac.jp"
            gateway = ["10.0.0.1", "10.0.1.1"]
            resolves = ["intranet.example.ac.jp"]
            """
        )
        profile = config.profiles[0]
        self.assertEqual(profile.dns_suffixes, ("example.ac.jp",))
        self.assertEqual(profile.gateways, ("10.0.0.1", "10.0.1.1"))
        self.assertEqual(profile.resolves, ("intranet.example.ac.jp",))
        # One probe, one DNS suffix, two gateways, one name to resolve.
        self.assertEqual(len(profile.conditions), 5)

    def test_routing_overrides_defaults(self):
        config = load(
            """
            [routing]
            direct_hosts = ["*.corp.example"]
            upstream_hosts = ["api.vendor.example"]
            """
        )
        self.assertEqual(config.direct_hosts, ("*.corp.example",))
        self.assertEqual(config.upstream_hosts, ("api.vendor.example",))

    def test_duplicate_profile_names_are_rejected(self):
        with self.assertRaisesRegex(ConfigError, "duplicate"):
            load(
                """
                [[profile]]
                name = "a"
                upstream = "http://one.example:8080"

                [[profile]]
                name = "a"
                upstream = "http://two.example:8080"
                """
            )

    def test_unknown_top_level_key_is_rejected(self):
        with self.assertRaisesRegex(ConfigError, "unknown top-level"):
            load("listne = 1")

    def test_unknown_profile_key_is_rejected(self):
        with self.assertRaisesRegex(ConfigError, "unknown keys"):
            load(
                """
                [[profile]]
                upstream = "http://proxy.example:8080"
                dnssuffix = "typo.example"
                """
            )

    def test_zero_timeout_is_rejected(self):
        with self.assertRaisesRegex(ConfigError, "greater than zero"):
            load("probe_timeout = 0")

    def test_timeouts_are_read(self):
        config = load("probe_timeout = 1.5\ndecision_ttl = 10\n")
        self.assertEqual(config.probe_timeout, 1.5)
        self.assertEqual(config.decision_ttl, 10.0)


class LoadFromDiskTests(unittest.TestCase):
    def write(self, data: bytes) -> Path:
        directory = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, directory, ignore_errors=True)
        path = directory / "proxyhop.toml"
        path.write_bytes(data)
        return path

    def test_plain_utf8(self):
        path = self.write(b'listen = "127.0.0.1:9000"\n')
        self.assertEqual(load_config(path).listen_port, 9000)

    def test_utf8_with_a_bom_is_accepted(self):
        # Windows PowerShell's Set-Content -Encoding utf8 writes a BOM, and
        # tomllib treats a BOM as a syntax error, so proxyhop strips it.
        path = self.write(b'\xef\xbb\xbflisten = "127.0.0.1:9000"\n')
        self.assertEqual(load_config(path).listen_port, 9000)

    def test_invalid_utf8_is_reported_clearly(self):
        path = self.write(b'listen = "\xff\xfe"\n')
        with self.assertRaisesRegex(ConfigError, "not valid UTF-8"):
            load_config(path)

    def test_invalid_toml_is_reported_clearly(self):
        path = self.write(b"this is not toml\n")
        with self.assertRaisesRegex(ConfigError, "not valid TOML"):
            load_config(path)

    def test_a_missing_file_is_reported_clearly(self):
        with self.assertRaisesRegex(ConfigError, "cannot read"):
            load_config(Path("no-such-directory") / "proxyhop.toml")

    def test_the_source_path_is_recorded(self):
        path = self.write(b"")
        self.assertEqual(load_config(path).source, path)


if __name__ == "__main__":
    unittest.main()
