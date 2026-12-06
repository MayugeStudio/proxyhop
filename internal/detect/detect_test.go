package detect

import (
	"slices"
	"testing"
)

func TestSuffixMatches(t *testing.T) {
	if !SuffixMatches("eng.Campus.example.", "campus.example") || !SuffixMatches("campus.example", ".campus.example") {
		t.Error("expected match")
	}
	if SuffixMatches("notcampus.example", "campus.example") || SuffixMatches("", "x") {
		t.Error("unexpected match")
	}
}

func TestParsers(t *testing.T) {
	resolv := "# c\nnameserver 1.1.1.1\nsearch a.example B.example\ndomain a.EXAMPLE ; dup\n"
	if got := ParseResolvConf(resolv); !slices.Equal(got, []string{"a.example", "B.example"}) {
		t.Errorf("resolv.conf: %v", got)
	}
	route := "Iface\tDestination\tGateway\neth0\t00000000\t0101A8C0\neth0\t0001A8C0\t00000000\n"
	if got := ParseProcNetRoute(route); !slices.Equal(got, []string{"192.168.1.1"}) {
		t.Errorf("/proc/net/route: %v", got)
	}
	scutil := "resolver #1\n  search domain[0] : corp.example\n  nameserver[0] : 10.0.0.53\n"
	if got := ParseScutilDNS(scutil); !slices.Equal(got, []string{"corp.example"}) {
		t.Errorf("scutil: %v", got)
	}
	if got := ParseMacOSRouteGet("   route to: default\n    gateway: 10.0.0.1\n"); !slices.Equal(got, []string{"10.0.0.1"}) {
		t.Errorf("route get: %v", got)
	}
}
