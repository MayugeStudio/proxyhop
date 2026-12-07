// Package server is the proxy itself.
//
// proxyhop speaks just enough HTTP to be a forward proxy:
//
//   - CONNECT host:port: the path everything HTTPS takes. proxyhop opens the
//     tunnel either directly or through the chosen upstream, answers 200, and
//     then moves bytes without looking at them. It never terminates TLS.
//   - GET http://host/path: absolute-form plain HTTP, rewritten to origin-form
//     when going direct and passed through when going upstream.
//   - GET /status: proxyhop's own state, as JSON, for the CLI.
//
// When an upstream connection fails, the upstream is put in cooldown and the
// request is retried once on whatever the router picks next. That retry is
// what makes walking out of the office invisible to the apps.
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MayugeStudio/proxyhop/internal/config"
	"github.com/MayugeStudio/proxyhop/internal/router"
)

var hopByHop = []string{
	"connection", "proxy-connection", "proxy-authorization", "keep-alive",
	"te", "trailer", "transfer-encoding", "upgrade",
}

// clientError is a request proxyhop will not act on; remoteError is a far end
// it could not reach. Both are answered with an HTTP status.
type statusError struct {
	status int
	msg    string
	remote bool
}

func (e *statusError) Error() string { return e.msg }

func clientErr(status int, format string, a ...any) error {
	return &statusError{status: status, msg: fmt.Sprintf(format, a...)}
}

func remoteErr(status int, format string, a ...any) error {
	return &statusError{status: status, msg: fmt.Sprintf(format, a...), remote: true}
}

// ---------------------------------------------------------------- idle conn

// idleConn gives every Read and Write its own deadline, so a connection is
// dropped only after idle_timeout with nothing moving in that direction.
type idleConn struct {
	net.Conn
	timeout time.Duration
}

func (c *idleConn) Read(p []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(p)
}

func (c *idleConn) Write(p []byte) (int, error) {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(p)
}

func (c *idleConn) CloseWrite() {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// ---------------------------------------------------------------- HTTP pieces

type header struct{ name, value string }

// readHead reads up to the blank line ending a request or response head. It
// returns the head and whatever arrived after it: a request body, or a TLS
// ClientHello pipelined behind a CONNECT. That leftover must be forwarded.
// A connection closed before any byte arrived yields an empty head.
func readHead(r io.Reader, limit int) (head, leftover []byte, err error) {
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 16*1024)
	for {
		if i := bytes.Index(buf, []byte("\r\n\r\n")); i >= 0 {
			return buf[:i+4], buf[i+4:], nil
		}
		if len(buf) > limit {
			return nil, nil, clientErr(431, "request head too large")
		}
		n, rerr := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if rerr != nil {
			if i := bytes.Index(buf, []byte("\r\n\r\n")); i >= 0 {
				return buf[:i+4], buf[i+4:], nil
			}
			if errors.Is(rerr, io.EOF) {
				if len(buf) == 0 {
					return nil, nil, nil
				}
				return nil, nil, clientErr(400, "connection closed mid-request")
			}
			return nil, nil, rerr
		}
	}
}

func parseHead(head []byte) (method, target, version string, headers []header, err error) {
	lines := strings.Split(string(head), "\r\n")
	parts := strings.Fields(lines[0])
	if len(parts) != 3 {
		return "", "", "", nil, clientErr(400, "malformed request line: %q", lines[0])
	}
	for _, line := range lines[1:] {
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return "", "", "", nil, clientErr(400, "malformed header line: %q", line)
		}
		headers = append(headers, header{strings.TrimSpace(name), strings.TrimSpace(value)})
	}
	return strings.ToUpper(parts[0]), parts[1], parts[2], headers, nil
}

func buildHead(requestLine string, headers []header, drop []string, add ...header) []byte {
	var b bytes.Buffer
	b.WriteString(requestLine + "\r\n")
	for _, h := range headers {
		if !slices.Contains(drop, strings.ToLower(h.name)) {
			b.WriteString(h.name + ": " + h.value + "\r\n")
		}
	}
	for _, h := range add {
		b.WriteString(h.name + ": " + h.value + "\r\n")
	}
	b.WriteString("\r\n")
	return b.Bytes()
}

// splitHostPort parses host:port, [v6]:port, host or [v6].
func splitHostPort(target string, defaultPort int) (string, int, error) {
	text := strings.TrimSpace(target)
	if text == "" {
		return "", 0, clientErr(400, "empty authority")
	}
	var host, port string
	if strings.HasPrefix(text, "[") {
		end := strings.Index(text, "]")
		if end == -1 {
			return "", 0, clientErr(400, "malformed authority: %q", target)
		}
		host, port = text[1:end], text[end+1:]
		if port == "" {
			return host, defaultPort, nil
		}
		if !strings.HasPrefix(port, ":") {
			return "", 0, clientErr(400, "malformed authority: %q", target)
		}
		port = port[1:]
	} else {
		i := strings.LastIndex(text, ":")
		if i == -1 {
			return text, defaultPort, nil
		}
		host, port = text[:i], text[i+1:]
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", 0, clientErr(400, "malformed port in %q", target)
	}
	return host, n, nil
}

// ---------------------------------------------------------------- relay

// relay moves bytes both ways. A clean EOF half-closes the other side, so
// request/response protocols finish; an error tears both sides down at once.
func relay(a, b *idleConn) {
	var wg sync.WaitGroup
	pump := func(dst, src *idleConn) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		if _, err := io.CopyBuffer(dst, src, buf); err != nil {
			a.Close()
			b.Close()
			return
		}
		dst.CloseWrite()
	}
	wg.Add(2)
	go pump(b, a)
	go pump(a, b)
	wg.Wait()
}

// ---------------------------------------------------------------- server

type Server struct {
	cfg    config.Config
	router *router.Router
	log    *slog.Logger
	ln     net.Listener
	stats  *stats
}

// Listen binds the configured address. Serve starts accepting.
func Listen(cfg config.Config, r *router.Router, log *slog.Logger) (*Server, error) {
	ln, err := net.Listen("tcp", cfg.ListenAddr())
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, router: r, log: log, ln: ln, stats: newStats()}, nil
}

func (s *Server) Addr() net.Addr { return s.ln.Addr() }

// Serve accepts connections until Close is called.
func (s *Server) Serve() error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			s.log.Warn("accept failed", "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go s.handle(conn)
	}
}

// Close stops accepting. Open tunnels are left to the process exit.
func (s *Server) Close() error { return s.ln.Close() }

func (s *Server) wrap(c net.Conn) *idleConn { return &idleConn{Conn: c, timeout: s.cfg.IdleTimeout} }

func (s *Server) handle(raw net.Conn) {
	client := s.wrap(raw)
	defer client.Close()
	peer := raw.RemoteAddr().String()

	err := s.serve(client)
	var se *statusError
	switch {
	case err == nil:
	case errors.As(err, &se):
		if se.remote {
			s.log.Warn(se.msg)
		} else {
			s.log.Warn("bad request", "from", peer, "err", se.msg)
		}
		respond(client, se.status, se.msg, "text/plain; charset=utf-8")
	default:
		s.log.Debug("connection ended", "from", peer, "err", err)
	}
}

func (s *Server) serve(client *idleConn) error {
	head, leftover, err := readHead(client, config.MaxHeadBytes)
	if err != nil || head == nil {
		return err
	}
	method, target, version, headers, err := parseHead(head)
	if err != nil {
		return err
	}
	switch {
	case method == "CONNECT":
		return s.proxied(func() error { return s.handleConnect(client, target, leftover) })
	case strings.Contains(target, "://"):
		return s.proxied(func() error {
			return s.handleAbsolute(client, method, target, version, headers, leftover)
		})
	default:
		return s.handleLocal(client, method, target)
	}
}

// proxied counts one proxied request and records it if it fails.
func (s *Server) proxied(fn func() error) error {
	s.stats.total.Add(1)
	err := fn()
	var se *statusError
	if errors.As(err, &se) {
		s.stats.recordFailure(se.msg)
	}
	return err
}

// relayCounted relays while counting the request as active.
func (s *Server) relayCounted(client, remote *idleConn) {
	s.stats.active.Add(1)
	defer s.stats.active.Add(-1)
	relay(client, remote)
}

func (s *Server) handleConnect(client *idleConn, target string, leftover []byte) error {
	host, port, err := splitHostPort(target, 443)
	if err != nil {
		return err
	}
	remote, up, err := s.open(host, port, true)
	if err != nil {
		return err
	}
	defer remote.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return err
	}
	if len(leftover) > 0 {
		if _, err := remote.Write(leftover); err != nil {
			return err
		}
	}
	s.log.Debug("CONNECT", "target", net.JoinHostPort(host, strconv.Itoa(port)), "via", up.Label())
	s.relayCounted(client, remote)
	return nil
}

func (s *Server) handleAbsolute(client *idleConn, method, target, version string, headers []header, leftover []byte) error {
	u, err := url.Parse(target)
	if err != nil {
		return clientErr(400, "malformed URL %q", target)
	}
	if u.Scheme != "http" {
		return clientErr(501, "cannot proxy %s:// in absolute form; use CONNECT", u.Scheme)
	}
	if u.Hostname() == "" {
		return clientErr(400, "no host in %q", target)
	}
	port := 80
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return clientErr(400, "malformed port in %q", target)
		}
	}
	remote, up, err := s.open(u.Hostname(), port, false)
	if err != nil {
		return err
	}
	defer remote.Close()

	add := []header{{"Connection", "close"}}
	line := method + " " + target + " " + version
	if up.IsDirect() {
		line = method + " " + u.RequestURI() + " " + version
	} else if auth := up.ProxyAuthorization(); auth != "" {
		add = append(add, header{"Proxy-Authorization", auth})
	}
	if _, err := remote.Write(buildHead(line, headers, hopByHop, add...)); err != nil {
		return err
	}
	if len(leftover) > 0 {
		if _, err := remote.Write(leftover); err != nil {
			return err
		}
	}
	s.log.Debug(method, "target", target, "via", up.Label())
	s.relayCounted(client, remote)
	return nil
}

func (s *Server) handleLocal(client *idleConn, method, target string) error {
	path := "/"
	if u, err := url.Parse(target); err == nil && u.Path != "" {
		path = u.Path
	}
	if method != "GET" && method != "HEAD" {
		return clientErr(405, "%s is not supported on %s", method, path)
	}
	switch path {
	case "/status":
		body, _ := json.MarshalIndent(s.stats.status(s.router.Snapshot()), "", "  ")
		respond(client, 200, string(body)+"\n", "application/json")
	case "/healthz", "/health":
		respond(client, 200, "ok\n", "text/plain; charset=utf-8")
	default:
		return clientErr(404, "proxyhop is a proxy, not a web server."+
			" Point HTTP_PROXY/HTTPS_PROXY at it, or try /status.")
	}
	return nil
}

// open connects to host:port, retrying once past a dead upstream.
func (s *Server) open(host string, port int, tunnel bool) (*idleConn, config.Upstream, error) {
	var tried []string
	for attempt := 0; attempt < 2; attempt++ {
		up, why := s.router.UpstreamFor(host)
		if slices.Contains(tried, up.Label()) {
			break
		}
		tried = append(tried, up.Label())

		var conn *idleConn
		var err error
		if up.IsDirect() {
			conn, err = s.connectDirect(host, port)
		} else {
			conn, err = s.connectViaUpstream(up, host, port, tunnel)
		}
		if err == nil {
			if up.IsDirect() {
				s.stats.direct.Add(1)
			} else {
				s.stats.upstream.Add(1)
			}
			return conn, up, nil
		}
		if up.IsDirect() || attempt == 1 {
			return nil, up, err
		}
		s.log.Warn("upstream failed; cooling it down and retrying",
			"upstream", up.Label(), "err", err, "chosen_by", why)
		s.router.ReportFailure(up)
		s.stats.failovers.Add(1)
	}
	return nil, config.Upstream{}, remoteErr(503, "no usable route to %s", net.JoinHostPort(host, strconv.Itoa(port)))
}

func (s *Server) connectDirect(host string, port int) (*idleConn, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, s.cfg.ConnectTimeout)
	if err != nil {
		return nil, remoteErr(502, "direct connection to %s failed: %v%s", addr, err, s.noUpstreamHint())
	}
	return s.wrap(conn), nil
}

// noUpstreamHint explains a failed direct connection when there is no proxy
// to fall back on. Apps report proxyhop's 502 as "the proxy refused the
// tunnel", which sends people looking at credentials; on a network that only
// lets traffic out through its own proxy, the real fix is to configure it.
func (s *Server) noUpstreamHint() string {
	for _, p := range s.cfg.Profiles {
		if !p.IsDirect() {
			return ""
		}
	}
	if s.cfg.Source == "" {
		return "; no config file, so proxyhop has no proxy to try" +
			" (if this network requires one, run 'proxyhop init' and set its address)"
	}
	return "; " + s.cfg.Source + " has no upstream proxy, so proxyhop has none to try" +
		" (if this network requires one, add a [[profile]] with its address)"
}

func (s *Server) connectViaUpstream(up config.Upstream, host string, port int, tunnel bool) (*idleConn, error) {
	raw, err := net.DialTimeout("tcp", up.Label(), s.cfg.ConnectTimeout)
	if err != nil {
		return nil, remoteErr(502, "cannot reach proxy %s: %v", up.Label(), err)
	}
	conn := s.wrap(raw)
	if !tunnel {
		return conn, nil
	}
	if err := handshake(conn, up, net.JoinHostPort(host, strconv.Itoa(port))); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func handshake(conn *idleConn, up config.Upstream, authority string) error {
	req := "CONNECT " + authority + " HTTP/1.1\r\nHost: " + authority + "\r\n"
	if auth := up.ProxyAuthorization(); auth != "" {
		req += "Proxy-Authorization: " + auth + "\r\n"
	}
	if _, err := conn.Write([]byte(req + "\r\n")); err != nil {
		return remoteErr(502, "proxy %s handshake failed: %v", up.Label(), err)
	}
	head, leftover, err := readHead(conn, config.MaxHeadBytes)
	if err != nil {
		return remoteErr(502, "proxy %s handshake failed: %v", up.Label(), err)
	}
	if head == nil {
		return remoteErr(502, "proxy %s closed the connection", up.Label())
	}
	statusLine, _, _ := strings.Cut(string(head), "\r\n")
	fields := strings.Fields(statusLine)
	code := 0
	if len(fields) >= 2 {
		code, _ = strconv.Atoi(fields[1])
	}
	if code == 0 {
		return remoteErr(502, "unreadable proxy response: %q", statusLine)
	}
	if code < 200 || code >= 300 {
		return remoteErr(502, "proxy %s refused CONNECT %s: %s", up.Label(), authority, statusLine)
	}
	if len(leftover) > 0 {
		// A compliant proxy sends nothing before the tunnel opens.
		return remoteErr(502, "proxy %s sent data before the tunnel opened", up.Label())
	}
	return nil
}

var reasons = map[int]string{
	200: "OK", 400: "Bad Request", 404: "Not Found", 405: "Method Not Allowed",
	431: "Request Header Fields Too Large", 501: "Not Implemented",
	502: "Bad Gateway", 503: "Service Unavailable",
}

func respond(w io.Writer, status int, body, contentType string) {
	reason, ok := reasons[status]
	if !ok {
		reason = "Error"
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, reason, contentType, len(body), body)
}
