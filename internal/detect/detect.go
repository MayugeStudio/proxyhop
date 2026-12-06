// Package detect reads network-location signals.
//
// Every signal is best-effort and side-effect free. When a signal cannot be
// read on the current platform it returns an empty result rather than an
// error, so a profile that depends on it simply does not match instead of
// taking the proxy down.
//
// Parsing of each platform's output lives in functions that take text, so it
// can be tested on any machine.
package detect

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"
)

// Signals is what the router asks about the network. Tests substitute a fake.
type Signals interface {
	TCPReachable(host string, port int, timeout time.Duration) bool
	Resolves(host string) bool
	DNSSearchDomains() []string
	DefaultGateways() []string
}

// Live reads signals from the machine proxyhop is running on.
type Live struct{}

func (Live) TCPReachable(host string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func (Live) Resolves(host string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err := net.DefaultResolver.LookupHost(ctx, host)
	return err == nil
}

func (Live) DNSSearchDomains() []string { return dnsSearchDomains() }

func (Live) DefaultGateways() []string { return defaultGateways() }

// SuffixMatches reports whether domain equals suffix or sits under it,
// case-insensitively.
func SuffixMatches(domain, suffix string) bool {
	d := strings.ToLower(strings.Trim(strings.TrimSpace(domain), "."))
	s := strings.ToLower(strings.Trim(strings.TrimSpace(suffix), "."))
	if d == "" || s == "" {
		return false
	}
	return d == s || strings.HasSuffix(d, "."+s)
}

// ParseResolvConf pulls search and domain entries out of resolv.conf text.
func ParseResolvConf(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line, _, _ = strings.Cut(line, ";")
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if k := strings.ToLower(fields[0]); k == "search" || k == "domain" {
			out = append(out, fields[1:]...)
		}
	}
	return dedupe(out)
}

// ParseProcNetRoute pulls IPv4 default gateways out of /proc/net/route text.
// The Gateway column is little-endian hex, so 0101A8C0 is 192.168.1.1.
func ParseProcNetRoute(text string) []string {
	var out []string
	lines := strings.Split(text, "\n")
	for _, line := range lines[min(1, len(lines)):] {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		raw, err := strconv.ParseUint(f[2], 16, 32)
		if err != nil || raw == 0 {
			continue
		}
		ip := net.IPv4(byte(raw), byte(raw>>8), byte(raw>>16), byte(raw>>24))
		out = append(out, ip.String())
	}
	return dedupe(out)
}

// ParseScutilDNS pulls search domains out of `scutil --dns` output.
func ParseScutilDNS(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(line)
		if !strings.HasPrefix(s, "search domain[") && !strings.HasPrefix(s, "domain ") {
			continue
		}
		if _, v, ok := strings.Cut(s, ":"); ok {
			if v = strings.TrimSpace(v); v != "" {
				out = append(out, v)
			}
		}
	}
	return dedupe(out)
}

// ParseMacOSRouteGet pulls the gateway out of `route -n get default` output.
func ParseMacOSRouteGet(text string) []string {
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(s, "gateway:"); ok {
			if v = strings.TrimSpace(v); v != "" {
				return []string{v}
			}
		}
	}
	return nil
}

// dedupe drops case-insensitive duplicates, keeping the first spelling.
func dedupe(values []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range values {
		k := strings.ToLower(v)
		if !seen[k] {
			seen[k] = true
			out = append(out, v)
		}
	}
	return out
}
