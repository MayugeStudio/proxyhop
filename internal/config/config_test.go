package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustParse(t *testing.T, text string) Config {
	t.Helper()
	cfg, err := Parse([]byte(text), "test.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

func parseErr(t *testing.T, text, want string) {
	t.Helper()
	_, err := Parse([]byte(text), "test.toml")
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want error containing %q, got %v", want, err)
	}
}

func TestDefaults(t *testing.T) {
	cfg := mustParse(t, "")
	if cfg.ListenAddr() != "127.0.0.1:3128" {
		t.Errorf("listen = %s", cfg.ListenAddr())
	}
	if len(cfg.Profiles) != 0 || cfg.DecisionTTL != 30*time.Second {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestFullConfig(t *testing.T) {
	t.Setenv("PH_PW", "s3cret")
	cfg := mustParse(t, `
listen = "127.0.0.1:9000"
probe_timeout = 0.5
decision_ttl = 10

[[profile]]
name = "campus"
upstream = "proxy01.campus.example:8080"
dns_suffix = "campus.example"

[[profile]]
name = "corp"
upstream = "http://alice@proxy.corp.example:3128"
upstream_password_env = "PH_PW"
gateway = ["10.0.0.1"]

[routing]
direct_hosts = ["*.internal"]
upstream_hosts = [".corp.example"]
`)
	if cfg.ListenPort != 9000 || cfg.ProbeTimeout != 500*time.Millisecond || cfg.DecisionTTL != 10*time.Second {
		t.Errorf("scalars: %+v", cfg)
	}
	if len(cfg.Profiles) != 2 {
		t.Fatalf("profiles: %+v", cfg.Profiles)
	}
	campus, corp := cfg.Profiles[0], cfg.Profiles[1]
	if campus.Upstream.Label() != "proxy01.campus.example:8080" || !campus.Probe {
		t.Errorf("campus: %+v", campus)
	}
	if got := corp.Upstream.ProxyAuthorization(); got != "Basic YWxpY2U6czNjcmV0" {
		t.Errorf("auth = %q", got)
	}
	if strings.Join(cfg.DirectHosts, ",") != "*.internal" {
		t.Errorf("direct_hosts = %v", cfg.DirectHosts)
	}
}

func TestBOMAccepted(t *testing.T) {
	cfg := mustParse(t, "\xEF\xBB\xBFlisten = \"127.0.0.1:4000\"\n")
	if cfg.ListenPort != 4000 {
		t.Errorf("port = %d", cfg.ListenPort)
	}
}

func TestErrors(t *testing.T) {
	parseErr(t, `bogus = 1`, "unknown top-level keys: bogus")
	parseErr(t, "[[profile]]\nname = \"x\"", "upstream is required")
	parseErr(t, "[[profile]]\nupstream = \"https://p:1\"", "over TLS")
	parseErr(t, "[[profile]]\nupstream = \"socks5://p:1\"", "only http://")
	parseErr(t, "[[profile]]\nupstream = \"p\"", "has no port")
	parseErr(t, "[[profile]]\nupstream = \"p:1\"\nprobe = false", "would always win")
	parseErr(t, "[[profile]]\nupstream = \"direct\"\nprobe = true", "nothing to probe")
	parseErr(t, "[[profile]]\nname=\"a\"\nupstream=\"p:1\"\n[[profile]]\nname=\"a\"\nupstream=\"q:1\"", "duplicate profile names: a")
	parseErr(t, "[[profile]]\nupstream = \"u@p:1\"\nupstream_password_env = \"PH_UNSET_VAR\"", "PH_UNSET_VAR, which is not set")
	parseErr(t, "decision_ttl = 0", "greater than zero")
	parseErr(t, "[routing]\nfoo = 1", "unknown keys in [routing]")
	parseErr(t, "listen = ", "not valid TOML")
}

func TestParseListen(t *testing.T) {
	for in, want := range map[string]string{
		"3128":         "127.0.0.1:3128",
		":8080":        "127.0.0.1:8080",
		"0.0.0.0:3128": "0.0.0.0:3128",
		"[::1]:3128":   "[::1]:3128",
	} {
		h, p, err := ParseListen(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := (Config{ListenHost: h, ListenPort: p}).ListenAddr(); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
	if _, _, err := ParseListen("host"); err == nil {
		t.Error("missing port accepted")
	}
}

func TestLoadMissing(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nope.toml"))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestDiscoverOverride(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.toml")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXYHOP_CONFIG", p)
	if Discover() != p {
		t.Errorf("Discover = %q", Discover())
	}
}
