package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func getStatus(t *testing.T, proxy string) Status {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Get("http://" + proxy + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st Status
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// waitIdle polls /status until no request is active; a tunnel's counter
// drops only after both sides have closed.
func waitIdle(t *testing.T, proxy string) Status {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := getStatus(t, proxy)
		if st.Connections.Active == 0 || time.Now().After(deadline) {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func sendConnect(t *testing.T, proxy, target string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	return c, bufio.NewReader(c)
}

func TestStatusEndpoint(t *testing.T) {
	st := getStatus(t, startProxy(t, ""))
	if st.Upstream != "direct" || st.StartedAt.IsZero() {
		t.Errorf("status = %+v", st)
	}
	if st.Connections != (Connections{}) || st.LastFailure != nil {
		t.Errorf("fresh proxy reports activity: %+v", st)
	}
}

func TestStatusCountsDirectTunnel(t *testing.T) {
	proxy := startProxy(t, "")
	tunnel(t, proxy, echoServer(t))
	st := waitIdle(t, proxy)
	if want := (Connections{Total: 1, Direct: 1}); st.Connections != want {
		t.Errorf("connections = %+v, want %+v", st.Connections, want)
	}
}

func TestStatusCountsActiveTunnel(t *testing.T) {
	proxy := startProxy(t, "")
	_, br := sendConnect(t, proxy, echoServer(t))
	if _, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"}); err != nil {
		t.Fatal(err)
	}
	if got := getStatus(t, proxy).Connections.Active; got != 1 {
		t.Errorf("active = %d while a tunnel is open, want 1", got)
	}
}

func TestStatusRecordsFailure(t *testing.T) {
	proxy := startProxy(t, "")
	ln := listen(t)
	dead := ln.Addr().String()
	ln.Close() // nothing listens here now
	c, br := sendConnect(t, proxy, dead)
	line, _ := br.ReadString('\n')
	c.Close()
	if !strings.HasPrefix(line, "HTTP/1.1 502") {
		t.Fatalf("got %q", line)
	}
	st := waitIdle(t, proxy)
	if want := (Connections{Total: 1, Failed: 1}); st.Connections != want {
		t.Errorf("connections = %+v, want %+v", st.Connections, want)
	}
	if st.LastFailure == nil || !strings.Contains(st.LastFailure.Error, dead) {
		t.Errorf("last_failure = %+v", st.LastFailure)
	}
}

func TestStatusCountsFailover(t *testing.T) {
	up, _ := fakeUpstream(t, true)
	proxy := startProxy(t, fmt.Sprintf("[[profile]]\nname=\"u\"\nupstream=%q\n", up))
	tunnel(t, proxy, echoServer(t))
	st := waitIdle(t, proxy)
	if want := (Connections{Total: 1, Direct: 1, Failovers: 1}); st.Connections != want {
		t.Errorf("connections = %+v, want %+v", st.Connections, want)
	}
	if _, ok := st.CoolingDown["u"]; !ok {
		t.Errorf("cooling_down = %v, want u", st.CoolingDown)
	}
}
