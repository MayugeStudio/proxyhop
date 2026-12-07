package router

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MayugeStudio/proxyhop/internal/config"
)

type fakeSignals struct {
	reachable map[string]bool
	resolves  map[string]bool
	domains   []string
	gateways  []string

	mu     sync.Mutex
	probes int
	// gate, when set, holds every TCP probe until it is closed, to stand
	// in for a slow network.
	gate chan struct{}
}

func (f *fakeSignals) TCPReachable(host string, port int, _ time.Duration) bool {
	f.mu.Lock()
	f.probes++
	gate := f.gate
	ok := f.reachable[config.Upstream{Host: host, Port: port}.Label()]
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return ok
}
func (f *fakeSignals) Resolves(h string) bool     { return f.resolves[h] }
func (f *fakeSignals) DNSSearchDomains() []string { return f.domains }
func (f *fakeSignals) DefaultGateways() []string  { return f.gateways }

func (f *fakeSignals) probeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probes
}

func (f *fakeSignals) set(label string, reachable bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reachable == nil {
		f.reachable = map[string]bool{}
	}
	f.reachable[label] = reachable
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func setup(t *testing.T, toml string, sig *fakeSignals) (*Router, *clock) {
	t.Helper()
	cfg, err := config.Parse([]byte(toml), "")
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Unix(1_000_000, 0)}
	return New(cfg, sig, c.now), c
}

const twoProxies = `
[[profile]]
name = "hq"
upstream = "hq:3128"
[[profile]]
name = "branch"
upstream = "branch:8080"
`

func TestFirstReachableWins(t *testing.T) {
	sig := &fakeSignals{reachable: map[string]bool{"branch:8080": true}}
	r, _ := setup(t, twoProxies, sig)
	if d := r.Decide(false); d.Profile != "branch" {
		t.Fatalf("decision = %s", d.Describe())
	}
}

func TestNothingReachableGoesDirect(t *testing.T) {
	r, _ := setup(t, twoProxies, &fakeSignals{})
	d := r.Decide(false)
	if !d.IsDirect() || d.Reason != noMatchReason {
		t.Fatalf("decision = %s", d.Describe())
	}
}

func TestDecisionIsCachedForTTL(t *testing.T) {
	sig := &fakeSignals{reachable: map[string]bool{"hq:3128": true}}
	r, c := setup(t, twoProxies, sig)
	r.Decide(false)
	r.Decide(false)
	if sig.probeCount() != 1 {
		t.Fatalf("probes = %d, want 1", sig.probeCount())
	}
	c.advance(31 * time.Second)
	r.Decide(false)
	if sig.probeCount() != 2 {
		t.Fatalf("probes after TTL = %d, want 2", sig.probeCount())
	}
}

func TestFailureCoolsDownAndRedecides(t *testing.T) {
	sig := &fakeSignals{reachable: map[string]bool{"hq:3128": true, "branch:8080": true}}
	r, c := setup(t, twoProxies, sig)
	hq := r.Decide(false).Upstream
	r.ReportFailure(hq)
	if d := r.Decide(false); d.Profile != "branch" {
		t.Fatalf("after failure: %s", d.Describe())
	}
	if _, ok := r.Snapshot().CoolingDown["hq"]; !ok {
		t.Error("snapshot does not show hq cooling down")
	}
	c.advance(61 * time.Second)
	if d := r.Decide(false); d.Profile != "hq" {
		t.Fatalf("after cooldown: %s", d.Describe())
	}
}

func TestConditionsMustAllHold(t *testing.T) {
	const toml = `
[[profile]]
name = "campus"
upstream = "p:8080"
dns_suffix = ["campus.example"]
gateway = ["10.0.0.1"]
`
	sig := &fakeSignals{
		reachable: map[string]bool{"p:8080": true},
		domains:   []string{"eng.campus.example"},
		gateways:  []string{"192.168.1.1"},
	}
	r, _ := setup(t, toml, sig)
	if d := r.Decide(true); !d.IsDirect() {
		t.Fatalf("gateway mismatch still chose %s", d.Describe())
	}
	if sig.probeCount() != 0 {
		t.Error("probed an upstream whose cheaper conditions had already failed")
	}
	sig.gateways = []string{"10.0.0.1"}
	if d := r.Decide(true); d.Profile != "campus" {
		t.Fatalf("decision = %s", d.Describe())
	}
}

func TestProbeReportsEveryCheck(t *testing.T) {
	sig := &fakeSignals{reachable: map[string]bool{"branch:8080": true}}
	r, _ := setup(t, twoProxies, sig)
	reps := r.Probe()
	if len(reps) != 2 || reps[0].Selected || !reps[1].Selected {
		t.Fatalf("reports = %+v", reps)
	}
	if !strings.Contains(reps[0].Checks[0].Label, "did not answer") {
		t.Errorf("label = %q", reps[0].Checks[0].Label)
	}
}

func TestRoutingLists(t *testing.T) {
	const toml = `
[[profile]]
name = "corp"
upstream = "p:1"
[routing]
direct_hosts = ["*.local", ".internal.example"]
upstream_hosts = ["*.partner.example"]
`
	r, _ := setup(t, toml, &fakeSignals{})
	cases := map[string]string{
		"printer.local":        "routing.direct_hosts",
		"git.internal.example": "routing.direct_hosts",
		"internal.example":     "routing.direct_hosts",
		"api.partner.example":  "routing.upstream_hosts",
		"example.com":          "direct",
	}
	for host, want := range cases {
		if _, why := r.UpstreamFor(host); why != want {
			t.Errorf("%s: %s, want %s", host, why, want)
		}
	}
}

func TestRefreshesInBackgroundBeforeExpiry(t *testing.T) {
	sig := &fakeSignals{reachable: map[string]bool{"hq:3128": true, "branch:8080": true}}
	r, c := setup(t, twoProxies, sig)
	if d := r.Decide(false); d.Profile != "hq" {
		t.Fatalf("first decision = %s", d.Describe())
	}

	// hq goes away and the network turns slow, late in the TTL.
	sig.set("hq:3128", false)
	sig.mu.Lock()
	sig.gate = make(chan struct{})
	sig.mu.Unlock()
	c.advance(25 * time.Second)

	got := make(chan Decision, 1)
	go func() { got <- r.Decide(false) }()
	select {
	case d := <-got:
		if d.Profile != "hq" {
			t.Fatalf("during refresh = %s, want the cached hq", d.Describe())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Decide waited for the probe instead of using the cached decision")
	}

	close(sig.gate)
	r.bg.Wait()
	if d := r.Decide(false); d.Profile != "branch" {
		t.Fatalf("after refresh = %s, want branch", d.Describe())
	}
}

func TestExpiredDecisionIsReevaluatedInPlace(t *testing.T) {
	sig := &fakeSignals{reachable: map[string]bool{"hq:3128": true}}
	r, c := setup(t, twoProxies, sig)
	r.Decide(false)
	sig.set("hq:3128", false)
	sig.set("branch:8080", true)
	c.advance(31 * time.Second)
	if d := r.Decide(false); d.Profile != "branch" {
		t.Fatalf("after expiry = %s, want branch at once", d.Describe())
	}
}

func TestRefreshStartedBeforeFailureIsDiscarded(t *testing.T) {
	sig := &fakeSignals{reachable: map[string]bool{"hq:3128": true, "branch:8080": true}}
	r, c := setup(t, twoProxies, sig)
	hq := r.Decide(false).Upstream

	sig.mu.Lock()
	sig.gate = make(chan struct{})
	sig.mu.Unlock()
	c.advance(25 * time.Second)
	r.Decide(false) // starts a refresh, which will find hq reachable
	for sig.probeCount() < 2 {
		time.Sleep(time.Millisecond)
	}
	r.ReportFailure(hq)
	close(sig.gate)
	r.bg.Wait()

	if d := r.Decide(false); d.Profile != "branch" {
		t.Fatalf("after failure = %s, want branch, not the stale refresh", d.Describe())
	}
}

func TestBurstAfterExpiryProbesOnce(t *testing.T) {
	sig := &fakeSignals{reachable: map[string]bool{"hq:3128": true}}
	r, c := setup(t, twoProxies, sig)
	r.Decide(false)
	c.advance(31 * time.Second)
	before := sig.probeCount()

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); r.Decide(false) }()
	}
	wg.Wait()
	r.bg.Wait()
	if n := sig.probeCount() - before; n != 1 {
		t.Fatalf("20 callers after expiry probed %d times, want 1", n)
	}
}
