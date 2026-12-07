// Package router chooses an upstream.
//
// The router answers one question, "for this hostname, right now, do I go
// through a proxy or straight out?", and keeps the answer for a few seconds so
// a burst of connections does not re-probe the network each time.
//
// Two things invalidate a cached answer: the TTL expiring, and a connection
// through the chosen upstream failing. The second is what makes moving between
// networks painless: the first connection after you unplug fails, the upstream
// is put in a cooldown, and everything after that re-decides without it.
package router

import (
	"fmt"
	"math"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/MayugeStudio/proxyhop/internal/config"
	"github.com/MayugeStudio/proxyhop/internal/detect"
)

const noMatchReason = "no profile matched"

// Decision is which profile won, and why.
type Decision struct {
	Profile  string
	Upstream config.Upstream
	Reason   string
	At       time.Time
}

func (d Decision) IsDirect() bool { return d.Upstream.IsDirect() }

func (d Decision) Describe() string {
	return fmt.Sprintf("%s -> %s (%s)", d.Profile, d.Upstream.Label(), d.Reason)
}

// Check is one evaluated condition.
type Check struct {
	Label  string `json:"check"`
	Passed bool   `json:"passed"`
}

// ProbeReport is what each profile's conditions evaluated to, for `proxyhop probe`.
type ProbeReport struct {
	Profile     string  `json:"name"`
	Upstream    string  `json:"upstream"`
	Selected    bool    `json:"selected"`
	CoolingDown bool    `json:"cooling_down"`
	Checks      []Check `json:"checks"`
}

func allPassed(checks []Check) bool {
	for _, c := range checks {
		if !c.Passed {
			return false
		}
	}
	return true
}

type Router struct {
	cfg     config.Config
	signals detect.Signals
	now     func() time.Time

	// mu guards the fields below and is never held across a probe, so a
	// slow probe does not stall requests that can use the cached decision.
	mu        sync.Mutex
	decision  *Decision
	cooldowns map[string]time.Time
	// gen counts ReportFailure calls. An evaluation that started before a
	// failure was reported may have chosen the failed upstream; it is
	// discarded rather than stored.
	gen        uint64
	refreshing bool

	// evalMu lets one evaluation run at a time, so a burst of requests after
	// the decision expired probes the network once, not once each.
	evalMu sync.Mutex
	bg     sync.WaitGroup // background refreshes, for tests
}

// New makes a router. A nil signals reads the live machine; a nil clock uses
// time.Now.
func New(cfg config.Config, signals detect.Signals, clock func() time.Time) *Router {
	if signals == nil {
		signals = detect.Live{}
	}
	if clock == nil {
		clock = time.Now
	}
	return &Router{cfg: cfg, signals: signals, now: clock, cooldowns: map[string]time.Time{}}
}

func (r *Router) Config() config.Config { return r.cfg }

// Decide returns the current upstream choice.
//
// While traffic keeps flowing, the decision never expires in a caller's
// path: once it is three quarters through decision_ttl, callers keep getting
// it while it is re-evaluated in the background. Only a decision that has
// fully expired (nothing asked for decision_ttl, which is also when a laptop
// has likely moved), a failure report, or force makes the caller wait for the
// probes. Waiting there is deliberate: going direct on a campus that blocks
// it costs connect_timeout, far more than a probe.
func (r *Router) Decide(force bool) Decision {
	r.mu.Lock()
	if !force && r.decision != nil {
		age := r.now().Sub(r.decision.At)
		if age < r.cfg.DecisionTTL {
			d := *r.decision
			if age >= r.cfg.DecisionTTL*3/4 && !r.refreshing {
				r.refreshing = true
				r.bg.Add(1)
				go r.refresh()
			}
			r.mu.Unlock()
			return d
		}
	}
	r.mu.Unlock()

	r.evalMu.Lock()
	defer r.evalMu.Unlock()
	if !force {
		// Another caller may have decided while this one waited.
		r.mu.Lock()
		if r.decision != nil && r.now().Sub(r.decision.At) < r.cfg.DecisionTTL {
			d := *r.decision
			r.mu.Unlock()
			return d
		}
		r.mu.Unlock()
	}
	return r.evaluateAndStore()
}

func (r *Router) refresh() {
	defer r.bg.Done()
	r.evalMu.Lock()
	r.evaluateAndStore()
	r.evalMu.Unlock()
	r.mu.Lock()
	r.refreshing = false
	r.mu.Unlock()
}

// evaluateAndStore probes without holding mu and stores the result, unless a
// failure was reported meanwhile; then it evaluates again, with the cooldown.
// Must be called with evalMu held.
func (r *Router) evaluateAndStore() Decision {
	for {
		r.mu.Lock()
		now, gen := r.now(), r.gen
		cooling := map[string]bool{}
		for name, until := range r.cooldowns {
			if until.After(now) {
				cooling[name] = true
			} else {
				delete(r.cooldowns, name)
			}
		}
		r.mu.Unlock()

		d := r.evaluate(now, cooling)

		r.mu.Lock()
		if r.gen == gen {
			r.decision = &d
			r.mu.Unlock()
			return d
		}
		r.mu.Unlock()
	}
}

// UpstreamFor is the upstream to use for one hostname, honouring the routing
// lists. The second result says which rule or profile decided it.
func (r *Router) UpstreamFor(host string) (config.Upstream, string) {
	if matchesAny(host, r.cfg.DirectHosts) {
		return config.Upstream{}, "routing.direct_hosts"
	}
	d := r.Decide(false)
	if d.IsDirect() && matchesAny(host, r.cfg.UpstreamHosts) {
		for _, p := range r.cfg.Profiles {
			if !p.IsDirect() {
				return p.Upstream, "routing.upstream_hosts"
			}
		}
	}
	return d.Upstream, d.Profile
}

// ReportFailure puts an upstream in cooldown after a connection through it failed.
func (r *Router) ReportFailure(u config.Upstream) {
	if u.IsDirect() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	until := r.now().Add(r.cfg.FailureCooldown)
	for _, p := range r.cfg.Profiles {
		if p.Upstream == u {
			r.cooldowns[p.Name] = until
		}
	}
	r.decision = nil
	r.gen++
}

// Snapshot is the JSON body of GET /status.
type Snapshot struct {
	Listen      string             `json:"listen"`
	Profile     string             `json:"profile"`
	Upstream    string             `json:"upstream"`
	Reason      string             `json:"reason"`
	AgeSeconds  float64            `json:"age_seconds"`
	DecisionTTL float64            `json:"decision_ttl"`
	CoolingDown map[string]float64 `json:"cooling_down"`
	Profiles    []string           `json:"profiles"`
	Config      *string            `json:"config"`
}

func round1(d time.Duration) float64 { return math.Round(d.Seconds()*10) / 10 }

func (r *Router) Snapshot() Snapshot {
	d := r.Decide(false)
	r.mu.Lock()
	now := r.now()
	cooling := map[string]float64{}
	for name, until := range r.cooldowns {
		if until.After(now) {
			cooling[name] = round1(until.Sub(now))
		}
	}
	r.mu.Unlock()

	s := Snapshot{
		Listen:      r.cfg.ListenAddr(),
		Profile:     d.Profile,
		Upstream:    d.Upstream.Label(),
		Reason:      d.Reason,
		AgeSeconds:  round1(now.Sub(d.At)),
		DecisionTTL: r.cfg.DecisionTTL.Seconds(),
		CoolingDown: cooling,
		Profiles:    []string{},
	}
	for _, p := range r.cfg.Profiles {
		s.Profiles = append(s.Profiles, p.Name)
	}
	if r.cfg.Source != "" {
		src := r.cfg.Source
		s.Config = &src
	}
	return s
}

// Probe evaluates every condition of every profile. Never cached.
func (r *Router) Probe() []ProbeReport {
	r.mu.Lock()
	now := r.now()
	cooldowns := make(map[string]time.Time, len(r.cooldowns))
	for k, v := range r.cooldowns {
		cooldowns[k] = v
	}
	r.mu.Unlock()

	var reports []ProbeReport
	chosen := false
	for _, p := range r.cfg.Profiles {
		rep := ProbeReport{
			Profile:     p.Name,
			Upstream:    p.Upstream.Label(),
			CoolingDown: cooldowns[p.Name].After(now),
			Checks:      r.checks(p, false),
		}
		if !chosen && allPassed(rep.Checks) && !rep.CoolingDown {
			rep.Selected = true
			chosen = true
		}
		reports = append(reports, rep)
	}
	return reports
}

// evaluate picks the first profile that is not cooling down and whose checks
// all pass. It probes the network, so it must not be called with r.mu held.
func (r *Router) evaluate(now time.Time, cooling map[string]bool) Decision {
	for _, p := range r.cfg.Profiles {
		if cooling[p.Name] {
			continue
		}
		checks := r.checks(p, true)
		if !allPassed(checks) {
			continue
		}
		labels := make([]string, len(checks))
		for i, c := range checks {
			labels[i] = c.Label
		}
		reason := strings.Join(labels, ", ")
		if reason == "" {
			reason = "unconditional"
		}
		return Decision{Profile: p.Name, Upstream: p.Upstream, Reason: reason, At: now}
	}
	return Decision{Profile: config.Direct, Reason: noMatchReason, At: now}
}

// checks evaluates a profile's conditions, cheapest first. With stopEarly it
// returns as soon as one fails, so a profile that cannot win does not cost a
// TCP probe.
func (r *Router) checks(p config.Profile, stopEarly bool) []Check {
	var out []Check
	add := func(label string, ok bool) bool {
		out = append(out, Check{label, ok})
		return ok || !stopEarly
	}

	for _, host := range p.Resolves {
		if !add(host+" resolves", r.signals.Resolves(host)) {
			return out
		}
	}
	if len(p.DNSSuffixes) > 0 {
		hit := ""
	suffixes:
		for _, suffix := range p.DNSSuffixes {
			for _, domain := range r.signals.DNSSearchDomains() {
				if detect.SuffixMatches(domain, suffix) {
					hit = domain + " under " + suffix
					break suffixes
				}
			}
		}
		label := hit
		if hit == "" {
			label = "no DNS search domain under " + strings.Join(p.DNSSuffixes, "/")
		}
		if !add(label, hit != "") {
			return out
		}
	}
	if len(p.Gateways) > 0 {
		hit := ""
	gateways:
		for _, gw := range r.signals.DefaultGateways() {
			for _, want := range p.Gateways {
				if gw == want {
					hit = "gateway " + gw
					break gateways
				}
			}
		}
		label := hit
		if hit == "" {
			label = "gateway not in " + strings.Join(p.Gateways, "/")
		}
		if !add(label, hit != "") {
			return out
		}
	}
	if p.Probe && !p.IsDirect() {
		ok := r.signals.TCPReachable(p.Upstream.Host, p.Upstream.Port, r.cfg.ProbeTimeout)
		verb := "did not answer"
		if ok {
			verb = "answered"
		}
		add(p.Upstream.Label()+" "+verb, ok)
	}
	return out
}

// matchesAny matches a hostname against glob patterns ("*.local") and
// leading-dot suffixes (".example.com").
func matchesAny(host string, patterns []string) bool {
	target := strings.ToLower(strings.Trim(strings.TrimSpace(host), "."))
	if target == "" {
		return false
	}
	for _, pat := range patterns {
		pat = strings.ToLower(strings.TrimSpace(pat))
		switch {
		case pat == "":
		case strings.HasPrefix(pat, "."):
			if detect.SuffixMatches(target, pat) {
				return true
			}
		default:
			if ok, _ := path.Match(pat, target); ok {
				return true
			}
		}
	}
	return false
}
