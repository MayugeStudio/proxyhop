package server

// End-to-end tests: a real proxyhop in front of fake upstream proxies and
// origins, all on loopback, so the actual socket paths are exercised,
// including failover when an upstream accepts TCP but refuses the tunnel.

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MayugeStudio/proxyhop/internal/config"
	"github.com/MayugeStudio/proxyhop/internal/router"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func acceptLoop(ln net.Listener, handle func(net.Conn)) {
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				handle(c)
			}()
		}
	}()
}

func echoServer(t *testing.T) string {
	ln := listen(t)
	acceptLoop(ln, func(c net.Conn) { io.Copy(c, c) })
	return ln.Addr().String()
}

// originServer answers every request with "hello" and records request lines.
func originServer(t *testing.T) (string, chan string) {
	ln := listen(t)
	seen := make(chan string, 10)
	acceptLoop(ln, func(c net.Conn) {
		head, _, err := readHead(c, config.MaxHeadBytes)
		if err != nil || head == nil {
			return
		}
		line, _, _ := strings.Cut(string(head), "\r\n")
		seen <- line
		fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\nhello")
	})
	return ln.Addr().String(), seen
}

// fakeUpstream is a CONNECT proxy. With refuse it accepts TCP but answers 403.
func fakeUpstream(t *testing.T, refuse bool) (string, chan string) {
	ln := listen(t)
	seen := make(chan string, 10)
	acceptLoop(ln, func(c net.Conn) {
		head, _, err := readHead(c, config.MaxHeadBytes)
		if err != nil || head == nil {
			return
		}
		method, target, _, _, _ := parseHead(head)
		seen <- method + " " + target
		if refuse || method != "CONNECT" {
			fmt.Fprint(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
			return
		}
		remote, err := net.Dial("tcp", target)
		if err != nil {
			fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
			return
		}
		defer remote.Close()
		fmt.Fprint(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		go io.Copy(remote, c)
		io.Copy(c, remote)
	})
	return ln.Addr().String(), seen
}

func startProxy(t *testing.T, toml string) string {
	t.Helper()
	cfg, err := config.Parse([]byte(toml), "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ListenHost, cfg.ListenPort = "127.0.0.1", 0
	cfg.DirectHosts = nil // the fakes live on 127.0.0.1
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := Listen(cfg, router.New(cfg, nil, nil), log)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	t.Cleanup(func() { srv.Close() })
	return srv.Addr().String()
}

// tunnel opens a CONNECT through the proxy and checks it echoes.
func tunnel(t *testing.T, proxy, target string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxy, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("CONNECT status %d", resp.StatusCode)
	}
	fmt.Fprint(c, "ping")
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo = %q, %v", buf, err)
	}
}

func recv(t *testing.T, ch chan string) string {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(3 * time.Second):
		t.Fatal("nothing received")
		return ""
	}
}

func TestConnectDirect(t *testing.T) {
	tunnel(t, startProxy(t, ""), echoServer(t))
}

func TestConnectViaUpstream(t *testing.T) {
	up, seen := fakeUpstream(t, false)
	proxy := startProxy(t, fmt.Sprintf("[[profile]]\nname=\"u\"\nupstream=%q\n", up))
	echo := echoServer(t)
	tunnel(t, proxy, echo)
	if got := recv(t, seen); got != "CONNECT "+echo {
		t.Errorf("upstream saw %q", got)
	}
}

func TestFailoverWhenUpstreamRefusesTunnel(t *testing.T) {
	up, seen := fakeUpstream(t, true)
	proxy := startProxy(t, fmt.Sprintf("[[profile]]\nname=\"u\"\nupstream=%q\n", up))
	tunnel(t, proxy, echoServer(t)) // succeeds, direct, after the refusal
	recv(t, seen)
}

func TestPlainHTTPDirectRewritesToOriginForm(t *testing.T) {
	origin, seen := originServer(t)
	proxy := startProxy(t, "")
	c, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET http://%s/a?b=1 HTTP/1.1\r\nHost: %s\r\nProxy-Connection: keep-alive\r\n\r\n", origin, origin)
	body, _ := io.ReadAll(c)
	if !strings.HasSuffix(string(body), "hello") {
		t.Errorf("body = %q", body)
	}
	if got := recv(t, seen); got != "GET /a?b=1 HTTP/1.1" {
		t.Errorf("origin saw %q", got)
	}
}

func TestBadRequest(t *testing.T) {
	c, err := net.Dial("tcp", startProxy(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "nonsense\r\n\r\n")
	line, _ := bufio.NewReader(c).ReadString('\n')
	if !strings.HasPrefix(line, "HTTP/1.1 400") {
		t.Errorf("got %q", line)
	}
}

// closedAddr is a loopback address nothing listens on.
func closedAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func connectBody(t *testing.T, proxy, target string) (int, string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxy, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "CONNECT"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestFailedDirectWithoutConfigSaysSo(t *testing.T) {
	status, body := connectBody(t, startProxy(t, ""), closedAddr(t))
	if status != 502 || !strings.Contains(body, "proxyhop init") {
		t.Errorf("got %d %q, want a 502 that points at 'proxyhop init'", status, body)
	}
}

func TestFailedDirectWithUpstreamHasNoHint(t *testing.T) {
	proxy := startProxy(t, fmt.Sprintf("[[profile]]\nname = \"down\"\nupstream = \"http://%s\"\n", closedAddr(t)))
	status, body := connectBody(t, proxy, closedAddr(t))
	if status != 502 || strings.Contains(body, "proxyhop init") || strings.Contains(body, "no upstream") {
		t.Errorf("got %d %q, want a plain 502", status, body)
	}
}
