// Command proxyhop is a local proxy that picks the right upstream for where
// you are.
//
// Build twice on Windows: once normally (proxyhop.exe, for the terminal) and
// once with -ldflags "-H=windowsgui" (proxyhopw.exe, for the Startup shortcut,
// so no console window flashes at logon). The windowless build has nowhere
// to print, so give it --log-file. From a terminal, 'proxyhop start' runs the
// console build detached instead, which opens no window either.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MayugeStudio/proxyhop/internal/config"
	"github.com/MayugeStudio/proxyhop/internal/router"
	"github.com/MayugeStudio/proxyhop/internal/server"
)

const version = "0.2.0-dev"

const exampleConfig = `# proxyhop configuration
#
# Profiles are tried in order. The first one whose conditions all hold wins.
# If none do, proxyhop connects directly.

listen = "127.0.0.1:3128"

# A profile with just an upstream is chosen whenever that upstream answers a
# TCP connection, which is the same question as "am I on its network?".
[[profile]]
name = "work"
upstream = "http://proxy.example.com:8080"

# Conditions can be narrowed when a probe alone is ambiguous, for example when
# two sites both run a proxy on the same address.
# [[profile]]
# name = "campus"
# upstream = "http://proxy01.campus.example.ac.jp:8080"
# dns_suffix = ["campus.example.ac.jp"]

# An authenticated upstream. Keep the password out of this file: name an
# environment variable instead.
# [[profile]]
# name = "corp"
# upstream = "http://alice@proxy.corp.example:3128"
# upstream_password_env = "PROXYHOP_CORP_PASSWORD"

[routing]
# Never send these through a proxy, wherever you are.
direct_hosts = ["localhost", "127.0.0.1", "::1", "*.local", "*.internal.example"]
`

const usage = `proxyhop: a local proxy that picks the right upstream for where you are.

usage: proxyhop <command> [flags]

commands:
  start    run the proxy in the background
  stop     stop the background proxy
  restart  stop, then start (do this after editing the config)
  run      serve the proxy in the foreground
  probe    show which profile would be chosen, and why, without serving
  status   ask a running proxyhop what it is doing
  init     write a starter config file
  env      print the shell lines that point tools at proxyhop
  version  print the version

Run 'proxyhop <command> -h' for a command's flags.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	cmds := map[string]func([]string) error{
		"run": cmdRun, "start": cmdStart, "stop": cmdStop, "restart": cmdRestart, "probe": cmdProbe, "status": cmdStatus, "init": cmdInit, "env": cmdEnv,
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Print(usage)
		return 0
	case "version", "--version":
		fmt.Println("proxyhop", version)
		return 0
	}
	cmd, ok := cmds[args[0]]
	if !ok {
		fmt.Fprintf(os.Stderr, "proxyhop: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	err := cmd(args[1:])
	var ee exitError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &ee):
		if ee.msg != "" {
			fmt.Fprintln(os.Stderr, "proxyhop:", ee.msg)
		}
		return ee.code
	default:
		fmt.Fprintln(os.Stderr, "proxyhop:", err)
		return 2
	}
}

type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }

func newFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	path := new(string)
	help := "config file (default: $PROXYHOP_CONFIG, then " + config.DefaultPath() + ")"
	fs.StringVar(path, "config", "", help)
	fs.StringVar(path, "c", "", "shorthand for -config")
	return fs, path
}

// loadConfig resolves and reads the config. With allowMissing, a file that
// does not exist yields the defaults (everything direct) and missing=true
// instead of an error.
func loadConfig(path string, allowMissing bool) (cfg config.Config, missing bool, err error) {
	if path == "" {
		path = config.Discover()
	}
	if path == "" {
		return config.Default(), false, nil
	}
	cfg, err = config.Load(path)
	if errors.Is(err, config.ErrNotFound) && allowMissing {
		return config.Default(), true, nil
	}
	return cfg, false, err
}

// ---------------------------------------------------------------- run

func cmdRun(args []string) error {
	fs, path := newFlags("run")
	listen := fs.String("listen", "", "override the listen address, e.g. 127.0.0.1:3128")
	verbose := fs.Bool("v", false, "log every connection's route")
	fs.BoolVar(verbose, "verbose", false, "same as -v")
	quiet := fs.Bool("quiet", false, "log warnings and errors only")
	logFile := fs.String("log-file", "", "append logs to this file instead of stderr")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var out io.Writer = os.Stderr
	if *logFile != "" {
		if err := os.MkdirAll(filepath.Dir(*logFile), 0o755); err != nil {
			return exitError{1, err.Error()}
		}
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return exitError{1, err.Error()}
		}
		defer f.Close()
		out = f
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	} else if *quiet {
		level = slog.LevelWarn
	}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))

	// fail logs before returning, because the windowless build has no stderr:
	// a proxy that dies silently at logon is exactly the failure to avoid.
	fail := func(code int, msg string) error {
		log.Error(msg)
		return exitError{code, msg}
	}

	cfg, missing, err := loadConfig(*path, true)
	if err != nil {
		return fail(2, err.Error())
	}
	if missing {
		log.Warn("config file not found; running with no profiles, so everything goes direct",
			"path", *path, "fix", "proxyhop init")
	}
	if *listen != "" {
		if cfg.ListenHost, cfg.ListenPort, err = config.ParseListen(*listen); err != nil {
			return fail(2, err.Error())
		}
	}

	r := router.New(cfg, nil, nil)
	srv, err := server.Listen(cfg, r, log)
	if err != nil {
		return fail(1, fmt.Sprintf("cannot listen on %s: %v", cfg.ListenAddr(), err))
	}

	log.Info("listening", "addr", srv.Addr().String(), "version", version)
	log.Info("route now", "route", r.Decide(false).Describe())
	if len(cfg.Profiles) == 0 && !missing {
		log.Warn("no profiles configured, so everything goes direct; run 'proxyhop init' to add an upstream")
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		log.Info("stopping")
		srv.Close()
	}()
	return srv.Serve()
}

// ---------------------------------------------------------------- probe

func cmdProbe(args []string) error {
	fs, path := newFlags("probe")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, _, err := loadConfig(*path, false)
	if err != nil {
		return err
	}
	r := router.New(cfg, nil, nil)
	reports := r.Probe()
	d := r.Decide(true)

	if *asJSON {
		var src *string
		if cfg.Source != "" {
			src = &cfg.Source
		}
		if reports == nil {
			reports = []router.ProbeReport{}
		}
		payload := map[string]any{
			"config": src,
			"chosen": map[string]string{
				"profile": d.Profile, "upstream": d.Upstream.Label(), "reason": d.Reason,
			},
			"profiles": reports,
		}
		b, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(b))
		return nil
	}

	src := cfg.Source
	if src == "" {
		src = "(none, everything goes direct)"
	}
	fmt.Printf("config   %s\nlisten   %s\n\n", src, cfg.ListenAddr())
	if len(reports) == 0 {
		fmt.Println("no profiles configured")
	}
	for _, rep := range reports {
		mark, suffix := "  ", ""
		if rep.Selected {
			mark = "->"
		}
		if rep.CoolingDown {
			suffix = " [cooling down]"
		}
		fmt.Printf("%s %s  (%s)%s\n", mark, rep.Profile, rep.Upstream, suffix)
		for _, c := range rep.Checks {
			verdict := "FAIL"
			if c.Passed {
				verdict = "pass"
			}
			fmt.Printf("     %s  %s\n", verdict, c.Label)
		}
	}
	fmt.Printf("\nchosen   %s\n", d.Describe())
	return nil
}

// ---------------------------------------------------------------- status

func cmdStatus(args []string) error {
	fs, path := newFlags("status")
	listen := fs.String("listen", "", "address of the running proxyhop")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var host string
	var port int
	var err error
	if *listen != "" {
		if host, port, err = config.ParseListen(*listen); err != nil {
			return err
		}
	} else {
		cfg, _, err := loadConfig(*path, true)
		if err != nil {
			return err
		}
		host, port = cfg.ListenHost, cfg.ListenPort
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	body, err := getStatus(addr)
	if err != nil {
		return exitError{1, fmt.Sprintf("no answer from %s (%v); start it with 'proxyhop start'", addr, err)}
	}
	fmt.Println(strings.TrimRight(body, "\n"))
	if st, err := parseStatus(body); err == nil {
		warnIfNoUpstream(st)
	}
	return nil
}

// getStatus talks to proxyhop over a raw socket. Going through net/http's
// client would honour HTTP_PROXY, which points at the very thing being asked.
func getStatus(addr string) (string, error) {
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /status HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("unexpected response: %s", resp.Status)
	}
	return string(b), nil
}

// ---------------------------------------------------------------- init

func cmdInit(args []string) error {
	fs, path := newFlags("init")
	force := fs.Bool("force", false, "overwrite an existing file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	p := *path
	if p == "" {
		p = config.DefaultPath()
	}
	if _, err := os.Stat(p); err == nil && !*force {
		return exitError{1, p + " already exists (use -force to overwrite)"}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(exampleConfig), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", p)
	fmt.Println("edit the upstream address, check it with 'proxyhop probe', then: proxyhop restart")
	return nil
}

// ---------------------------------------------------------------- env

func cmdEnv(args []string) error {
	fs, path := newFlags("env")
	shell := fs.String("shell", "auto", "output flavour: auto, posix, powershell or cmd")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, _, err := loadConfig(*path, true)
	if err != nil {
		return err
	}
	url := "http://" + cfg.ListenAddr()
	noProxy := strings.Join(cfg.DirectHosts, ",")
	if noProxy == "" {
		noProxy = "localhost,127.0.0.1"
	}
	sh := *shell
	if sh == "auto" {
		sh = "posix"
		if runtime.GOOS == "windows" {
			sh = "powershell"
		}
	}
	switch sh {
	case "posix":
		fmt.Printf("export HTTP_PROXY=%q\nexport HTTPS_PROXY=%q\nexport NO_PROXY=%q\n", url, url, noProxy)
	case "powershell":
		fmt.Printf("$env:HTTP_PROXY = %q\n$env:HTTPS_PROXY = %q\n$env:NO_PROXY = %q\n", url, url, noProxy)
	case "cmd":
		fmt.Printf("set HTTP_PROXY=%s\nset HTTPS_PROXY=%s\nset NO_PROXY=%s\n", url, url, noProxy)
	default:
		return fmt.Errorf("unknown shell %q (want auto, posix, powershell or cmd)", sh)
	}
	return nil
}
