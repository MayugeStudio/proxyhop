package server

import (
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MayugeStudio/proxyhop/internal/router"
)

// stats counts proxied requests (CONNECT and absolute-form HTTP). proxyhop's
// own endpoints such as /status are not counted.
type stats struct {
	started   time.Time
	active    atomic.Int64
	total     atomic.Int64
	direct    atomic.Int64
	upstream  atomic.Int64
	failed    atomic.Int64
	failovers atomic.Int64

	mu          sync.Mutex
	lastFailure *Failure
}

// Connections is the "connections" object in GET /status.
type Connections struct {
	// Active is how many tunnels or requests are being relayed right now.
	Active int64 `json:"active"`
	// Total is every proxied request since start, including failed ones.
	Total int64 `json:"total"`
	// Direct and ViaUpstream count requests that were connected, by route.
	Direct      int64 `json:"direct"`
	ViaUpstream int64 `json:"via_upstream"`
	// Failed is requests answered with an error because no route worked.
	Failed int64 `json:"failed"`
	// Failovers is how often an upstream failed and the request was retried.
	Failovers int64 `json:"failovers"`
}

// Failure is the most recent request proxyhop could not serve.
type Failure struct {
	At    time.Time `json:"at"`
	Error string    `json:"error"`
}

// Status is the body of GET /status: the router's decision plus activity.
type Status struct {
	router.Snapshot
	// PID lets 'proxyhop stop' find the process that answered.
	PID           int         `json:"pid"`
	StartedAt     time.Time   `json:"started_at"`
	UptimeSeconds float64     `json:"uptime_seconds"`
	Connections   Connections `json:"connections"`
	LastFailure   *Failure    `json:"last_failure"`
}

func newStats() *stats { return &stats{started: time.Now()} }

func (st *stats) recordFailure(msg string) {
	st.failed.Add(1)
	st.mu.Lock()
	st.lastFailure = &Failure{At: time.Now().Round(time.Second), Error: msg}
	st.mu.Unlock()
}

func (st *stats) status(snap router.Snapshot) Status {
	st.mu.Lock()
	last := st.lastFailure
	st.mu.Unlock()
	return Status{
		Snapshot:      snap,
		PID:           os.Getpid(),
		StartedAt:     st.started.Round(time.Second),
		UptimeSeconds: math.Round(time.Since(st.started).Seconds()),
		Connections: Connections{
			Active:      st.active.Load(),
			Total:       st.total.Load(),
			Direct:      st.direct.Load(),
			ViaUpstream: st.upstream.Load(),
			Failed:      st.failed.Load(),
			Failovers:   st.failovers.Load(),
		},
		LastFailure: last,
	}
}
