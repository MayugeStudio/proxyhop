// Package config is the configuration model for proxyhop.
//
// A config file lists profiles in priority order. Each profile names an
// upstream proxy plus the conditions under which that upstream is the right
// one to use. The first profile whose conditions all hold wins; if none do,
// proxyhop connects directly.
//
// The common case needs no conditions at all: a profile with an upstream and
// nothing else is selected whenever that upstream answers a TCP connect, which
// is exactly "am I on the network that has this proxy?".
package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

const (
	// Direct is the label of the "no proxy" route.
	Direct        = "direct"
	DefaultListen = "127.0.0.1:3128"
	// MaxHeadBytes caps the size of a request head proxyhop will read.
	MaxHeadBytes = 64 * 1024
)

// DefaultDirectHosts never go through a proxy unless the config says otherwise.
var DefaultDirectHosts = []string{"localhost", "127.0.0.1", "::1", "*.local", "*.localhost"}

// Error is a config file that cannot be used as written.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errorf(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

// ErrNotFound is returned by Load when the file does not exist.
var ErrNotFound = errors.New("config file not found")

// Upstream is where a connection is handed to. The zero value means direct.
type Upstream struct {
	Host     string
	Port     int
	Username string
	Password string
	HasAuth  bool
}

func (u Upstream) IsDirect() bool { return u.Host == "" }

func (u Upstream) Label() string {
	if u.IsDirect() {
		return Direct
	}
	return net.JoinHostPort(u.Host, strconv.Itoa(u.Port))
}

// ProxyAuthorization is the Proxy-Authorization header value, or "" when the
// upstream is unauthenticated.
func (u Upstream) ProxyAuthorization() string {
	if !u.HasAuth {
		return ""
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u.Username+":"+u.Password))
}

// Profile is one candidate upstream plus the conditions for choosing it.
type Profile struct {
	Name        string
	Upstream    Upstream
	Probe       bool
	DNSSuffixes []string
	Gateways    []string
	Resolves    []string
}

func (p Profile) IsDirect() bool { return p.Upstream.IsDirect() }

// Conditions lists what this profile tests, for `proxyhop probe`.
func (p Profile) Conditions() []string {
	var out []string
	if p.Probe && !p.IsDirect() {
		out = append(out, fmt.Sprintf("upstream %s accepts a connection", p.Upstream.Label()))
	}
	for _, s := range p.DNSSuffixes {
		out = append(out, "a DNS search domain under "+s)
	}
	for _, g := range p.Gateways {
		out = append(out, "default gateway "+g)
	}
	for _, h := range p.Resolves {
		out = append(out, h+" resolves")
	}
	return out
}

type Config struct {
	ListenHost      string
	ListenPort      int
	Profiles        []Profile
	DirectHosts     []string
	UpstreamHosts   []string
	ProbeTimeout    time.Duration
	ConnectTimeout  time.Duration
	DecisionTTL     time.Duration
	FailureCooldown time.Duration
	IdleTimeout     time.Duration
	// Source is the file this config was read from, or "" for the defaults.
	Source string
}

// Default is the config proxyhop runs with when there is no file: listen on
// 127.0.0.1:3128 and send everything direct.
func Default() Config {
	return Config{
		ListenHost:      "127.0.0.1",
		ListenPort:      3128,
		DirectHosts:     slices.Clone(DefaultDirectHosts),
		ProbeTimeout:    800 * time.Millisecond,
		ConnectTimeout:  10 * time.Second,
		DecisionTTL:     30 * time.Second,
		FailureCooldown: 60 * time.Second,
		IdleTimeout:     300 * time.Second,
	}
}

func (c Config) ListenAddr() string {
	return net.JoinHostPort(c.ListenHost, strconv.Itoa(c.ListenPort))
}

// ------------------------------------------------------------------ parsing

// ParseListen parses host:port, [v6]:port or a bare port.
func ParseListen(value string) (string, int, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", 0, errorf("listen must not be empty")
	}
	if isDigits(text) {
		port, err := parsePort(text)
		return "127.0.0.1", port, err
	}
	if strings.HasPrefix(text, "[") {
		end := strings.Index(text, "]")
		if end == -1 || !strings.HasPrefix(text[end+1:], ":") {
			return "", 0, errorf("listen %q is not host:port", value)
		}
		port, err := parsePort(text[end+2:])
		return text[1:end], port, err
	}
	i := strings.LastIndex(text, ":")
	if i == -1 {
		return "", 0, errorf("listen %q is missing a port", value)
	}
	host := text[:i]
	if host == "" {
		host = "127.0.0.1"
	}
	port, err := parsePort(text[i+1:])
	return host, port, err
}

// ParseUpstream accepts "direct", "http://host:port",
// "http://user:pass@host:port" and the bare "host:port" shorthand. When
// passwordEnv is set the password is read from that environment variable.
func ParseUpstream(value, passwordEnv string) (Upstream, error) {
	text := strings.TrimSpace(value)
	if text == "" || strings.EqualFold(text, Direct) {
		return Upstream{}, nil
	}
	spec := text
	if !strings.Contains(text, "://") {
		spec = "http://" + text
	}
	u, err := url.Parse(spec)
	if err != nil {
		return Upstream{}, errorf("upstream %q: %v", value, err)
	}
	switch u.Scheme {
	case "http":
	case "https":
		return Upstream{}, errorf("upstream %q: talking to the proxy itself over TLS is not"+
			" supported; use http:// for the proxy address", value)
	default:
		return Upstream{}, errorf("upstream %q uses scheme %q; only http:// is supported"+
			" (the tunnel inside it is still TLS)", value, u.Scheme)
	}
	if u.Hostname() == "" {
		return Upstream{}, errorf("upstream %q has no host", value)
	}
	if u.Port() == "" {
		return Upstream{}, errorf("upstream %q has no port", value)
	}
	port, err := parsePort(u.Port())
	if err != nil {
		return Upstream{}, err
	}
	up := Upstream{Host: u.Hostname(), Port: port}
	if u.User != nil && u.User.Username() != "" {
		up.HasAuth = true
		up.Username = u.User.Username()
		up.Password, _ = u.User.Password()
	}
	if passwordEnv != "" {
		pw, ok := os.LookupEnv(passwordEnv)
		if !ok {
			return Upstream{}, errorf("upstream_password_env names %s, which is not set", passwordEnv)
		}
		if !up.HasAuth {
			return Upstream{}, errorf("upstream_password_env needs a username in the upstream URL")
		}
		up.Password = pw
	}
	return up, nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func parsePort(s string) (int, error) {
	port, err := strconv.Atoi(s)
	if err != nil {
		return 0, errorf("%q is not a port number", s)
	}
	if port < 1 || port > 65535 {
		return 0, errorf("port %d is out of range", port)
	}
	return port, nil
}

func stringList(raw any, where string) ([]string, error) {
	var items []any
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case string:
		items = []any{v}
	case []any:
		items = v
	case []string:
		for _, s := range v {
			items = append(items, s)
		}
	default:
		return nil, errorf("%s must be a string or a list of strings", where)
	}
	out := []string{}
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, errorf("%s must be a string or a list of strings", where)
		}
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func seconds(raw any, where string, fallback time.Duration) (time.Duration, error) {
	var f float64
	switch v := raw.(type) {
	case nil:
		return fallback, nil
	case int64:
		f = float64(v)
	case float64:
		f = v
	default:
		return 0, errorf("%s must be a number", where)
	}
	if f <= 0 {
		return 0, errorf("%s must be greater than zero", where)
	}
	return time.Duration(f * float64(time.Second)), nil
}

func unknownKeys(table map[string]any, allowed ...string) []string {
	var out []string
	for k := range table {
		if !slices.Contains(allowed, k) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func profileFromTable(table map[string]any, index int) (Profile, error) {
	if bad := unknownKeys(table, "name", "upstream", "upstream_password_env", "probe",
		"dns_suffix", "gateway", "resolves"); len(bad) > 0 {
		return Profile{}, errorf("[[profile]] #%d has unknown keys: %s", index+1, strings.Join(bad, ", "))
	}

	name := fmt.Sprintf("profile-%d", index+1)
	if raw, ok := table["name"]; ok {
		s, ok := raw.(string)
		if !ok {
			return Profile{}, errorf("[[profile]] #%d: name must be a string", index+1)
		}
		if s != "" {
			name = s
		}
	}

	rawUpstream, ok := table["upstream"]
	if !ok {
		return Profile{}, errorf("[[profile]] %s: upstream is required", name)
	}
	upstreamText, ok := rawUpstream.(string)
	if !ok {
		return Profile{}, errorf("[[profile]] %s: upstream must be a string", name)
	}
	passwordEnv := ""
	if raw, ok := table["upstream_password_env"]; ok {
		if passwordEnv, ok = raw.(string); !ok {
			return Profile{}, errorf("[[profile]] %s: upstream_password_env must be a string", name)
		}
	}
	upstream, err := ParseUpstream(upstreamText, passwordEnv)
	if err != nil {
		return Profile{}, err
	}

	probe := !upstream.IsDirect()
	if raw, ok := table["probe"]; ok {
		if probe, ok = raw.(bool); !ok {
			return Profile{}, errorf("[[profile]] %s: probe must be true or false", name)
		}
	}
	if probe && upstream.IsDirect() {
		return Profile{}, errorf("[[profile]] %s: probe cannot be true for a direct profile;"+
			" there is nothing to probe", name)
	}

	p := Profile{Name: name, Upstream: upstream, Probe: probe}
	if p.DNSSuffixes, err = stringList(table["dns_suffix"], "[[profile]] "+name+": dns_suffix"); err != nil {
		return Profile{}, err
	}
	if p.Gateways, err = stringList(table["gateway"], "[[profile]] "+name+": gateway"); err != nil {
		return Profile{}, err
	}
	if p.Resolves, err = stringList(table["resolves"], "[[profile]] "+name+": resolves"); err != nil {
		return Profile{}, err
	}
	if len(p.Conditions()) == 0 && !p.IsDirect() {
		return Profile{}, errorf("[[profile]] %s: an upstream profile with probe = false needs at"+
			" least one of dns_suffix, gateway or resolves, or it would always win", name)
	}
	return p, nil
}

// FromMap builds a Config from already-decoded TOML.
func FromMap(data map[string]any, source string) (Config, error) {
	cfg := Default()
	cfg.Source = source

	if bad := unknownKeys(data, "listen", "probe_timeout", "connect_timeout", "decision_ttl",
		"failure_cooldown", "idle_timeout", "profile", "routing"); len(bad) > 0 {
		return Config{}, errorf("unknown top-level keys: %s", strings.Join(bad, ", "))
	}

	listen := DefaultListen
	if raw, ok := data["listen"]; ok {
		s, ok := raw.(string)
		if !ok {
			return Config{}, errorf("listen must be a string like \"127.0.0.1:3128\"")
		}
		listen = s
	}
	var err error
	if cfg.ListenHost, cfg.ListenPort, err = ParseListen(listen); err != nil {
		return Config{}, err
	}

	var tables []map[string]any
	switch v := data["profile"].(type) {
	case nil:
	case map[string]any:
		tables = []map[string]any{v}
	case []map[string]any:
		tables = v
	case []any:
		for _, item := range v {
			t, ok := item.(map[string]any)
			if !ok {
				return Config{}, errorf("each [[profile]] entry must be a table")
			}
			tables = append(tables, t)
		}
	default:
		return Config{}, errorf("profile must be a list of [[profile]] tables")
	}
	seen := map[string]bool{}
	var dupes []string
	for i, t := range tables {
		p, err := profileFromTable(t, i)
		if err != nil {
			return Config{}, err
		}
		if seen[p.Name] && !slices.Contains(dupes, p.Name) {
			dupes = append(dupes, p.Name)
		}
		seen[p.Name] = true
		cfg.Profiles = append(cfg.Profiles, p)
	}
	if len(dupes) > 0 {
		slices.Sort(dupes)
		return Config{}, errorf("duplicate profile names: %s", strings.Join(dupes, ", "))
	}

	routing := map[string]any{}
	if raw, ok := data["routing"]; ok {
		if routing, ok = raw.(map[string]any); !ok {
			return Config{}, errorf("routing must be a table")
		}
	}
	if bad := unknownKeys(routing, "direct_hosts", "upstream_hosts"); len(bad) > 0 {
		return Config{}, errorf("unknown keys in [routing]: %s", strings.Join(bad, ", "))
	}
	if _, ok := routing["direct_hosts"]; ok {
		if cfg.DirectHosts, err = stringList(routing["direct_hosts"], "routing.direct_hosts"); err != nil {
			return Config{}, err
		}
	}
	if cfg.UpstreamHosts, err = stringList(routing["upstream_hosts"], "routing.upstream_hosts"); err != nil {
		return Config{}, err
	}

	for _, d := range []struct {
		key string
		dst *time.Duration
	}{
		{"probe_timeout", &cfg.ProbeTimeout},
		{"connect_timeout", &cfg.ConnectTimeout},
		{"decision_ttl", &cfg.DecisionTTL},
		{"failure_cooldown", &cfg.FailureCooldown},
		{"idle_timeout", &cfg.IdleTimeout},
	} {
		if *d.dst, err = seconds(data[d.key], d.key, *d.dst); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

// Parse reads TOML text. A UTF-8 BOM is accepted, because Windows
// PowerShell's Set-Content writes one.
func Parse(raw []byte, source string) (Config, error) {
	raw = bytes.TrimPrefix(raw, []byte("\xEF\xBB\xBF"))
	if !utf8.Valid(raw) {
		return Config{}, errorf("%s is not valid UTF-8", sourceName(source))
	}
	var data map[string]any
	if err := toml.Unmarshal(raw, &data); err != nil {
		return Config{}, errorf("%s is not valid TOML: %v", sourceName(source), err)
	}
	return FromMap(data, source)
}

func sourceName(source string) string {
	if source == "" {
		return "config"
	}
	return source
}

// Load reads a config file. A missing file yields an error wrapping ErrNotFound.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, fmt.Errorf("no config file at %s: %w", path, ErrNotFound)
	}
	if err != nil {
		return Config{}, errorf("cannot read %s: %v", path, err)
	}
	return Parse(raw, path)
}

// ------------------------------------------------------------------ locations

// DefaultPath is where proxyhop keeps its config when no path is given:
// %APPDATA% on Windows, ~/Library/Application Support on macOS,
// $XDG_CONFIG_HOME or ~/.config elsewhere.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "proxyhop", "proxyhop.toml")
}

// Discover returns the config file proxyhop would use: $PROXYHOP_CONFIG if
// set, otherwise the default path if it exists, otherwise "".
func Discover() string {
	if p := os.Getenv("PROXYHOP_CONFIG"); p != "" {
		return p
	}
	if st, err := os.Stat(DefaultPath()); err == nil && st.Mode().IsRegular() {
		return DefaultPath()
	}
	return ""
}
