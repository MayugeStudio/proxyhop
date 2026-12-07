package main

// start, stop and restart: running proxyhop in the background without a
// service manager. start re-runs this same binary as 'proxyhop run' detached
// from the terminal; stop asks the running proxyhop for its pid over /status
// and ends that process.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// defaultLogFile is where a background proxyhop logs: on Windows
// %LOCALAPPDATA%\proxyhop\proxyhop.log, the same file the installer's
// Startup shortcut uses.
func defaultLogFile() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "proxyhop", "proxyhop.log")
}

// runningStatus is the part of GET /status that start, stop and status read.
type runningStatus struct {
	PID      int      `json:"pid"`
	Profiles []string `json:"profiles"`
	Config   *string  `json:"config"`
}

func parseStatus(body string) (runningStatus, error) {
	var st runningStatus
	err := json.Unmarshal([]byte(body), &st)
	return st, err
}

// listenAddr is the address the proxyhop configured by path listens on.
func listenAddr(path string) (string, error) {
	cfg, _, err := loadConfig(path, true)
	if err != nil {
		return "", err
	}
	return cfg.ListenAddr(), nil
}

func daemonFlags(name string) (fsParse func([]string) error, path, logFile *string) {
	fs, path := newFlags(name)
	logFile = new(string)
	if name != "stop" {
		fs.StringVar(logFile, "log-file", defaultLogFile(), "where the background proxyhop logs")
	}
	return fs.Parse, path, logFile
}

func cmdStart(args []string) error {
	parse, path, logFile := daemonFlags("start")
	if err := parse(args); err != nil {
		return err
	}
	return startBackground(*path, *logFile)
}

func cmdStop(args []string) error {
	parse, path, _ := daemonFlags("stop")
	if err := parse(args); err != nil {
		return err
	}
	_, err := stopBackground(*path)
	return err
}

func cmdRestart(args []string) error {
	parse, path, logFile := daemonFlags("restart")
	if err := parse(args); err != nil {
		return err
	}
	if _, err := stopBackground(*path); err != nil {
		return err
	}
	return startBackground(*path, *logFile)
}

func startBackground(path, logFile string) error {
	addr, err := listenAddr(path)
	if err != nil {
		return err
	}
	if _, err := getStatus(addr); err == nil {
		fmt.Println("proxyhop is already running on", addr)
		fmt.Println("to pick up a config change: proxyhop restart")
		return nil
	}

	exe, err := os.Executable()
	if err != nil {
		return exitError{1, "cannot find the proxyhop binary: " + err.Error()}
	}
	childArgs := []string{"run", "--quiet", "--log-file", logFile}
	if path != "" {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		childArgs = append(childArgs, "--config", path)
	}
	// Run in the binary's directory, not the caller's: on Windows a running
	// process keeps its working directory from being deleted or renamed.
	proc, err := spawnDetached(exe, childArgs, filepath.Dir(exe))
	if err != nil {
		return exitError{1, "cannot start proxyhop: " + err.Error()}
	}
	// A child that cannot start (bad config, port taken) exits at once; notice
	// that instead of waiting out the deadline.
	exited := make(chan struct{})
	go func() { _, _ = proc.Wait(); close(exited) }()

	msg := fmt.Sprintf("proxyhop did not answer on %s within 10s", addr)
	deadline := time.Now().Add(10 * time.Second)
poll:
	for time.Now().Before(deadline) {
		if body, err := getStatus(addr); err == nil {
			fmt.Printf("proxyhop started on %s (pid %d)\nlogs: %s\n", addr, proc.Pid, logFile)
			if st, err := parseStatus(body); err == nil {
				warnIfNoUpstream(st)
			}
			return nil
		}
		select {
		case <-exited:
			msg = "proxyhop exited right after starting"
			break poll
		case <-time.After(200 * time.Millisecond):
		}
	}
	if tail := lastLines(logFile, 10); tail != "" {
		msg += "; the end of " + logFile + ":\n" + tail
	}
	return exitError{1, msg}
}

// stopBackground ends the proxyhop answering on the configured address. It
// reports whether one was running.
func stopBackground(path string) (bool, error) {
	addr, err := listenAddr(path)
	if err != nil {
		return false, err
	}
	body, err := getStatus(addr)
	if err != nil {
		fmt.Println("proxyhop is not running on", addr)
		return false, nil
	}
	st, err := parseStatus(body)
	if err != nil || st.PID == 0 {
		return false, exitError{1, "the proxyhop on " + addr + " does not report its pid" +
			" (it predates 'proxyhop stop'); stop it by hand this once"}
	}
	proc, err := os.FindProcess(st.PID)
	if err != nil {
		return false, exitError{1, fmt.Sprintf("cannot find pid %d: %v", st.PID, err)}
	}
	if err := terminate(proc); err != nil {
		return false, exitError{1, fmt.Sprintf("cannot stop pid %d: %v", st.PID, err)}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !answers(addr) {
			fmt.Printf("stopped proxyhop on %s (pid %d)\n", addr, st.PID)
			return true, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false, exitError{1, fmt.Sprintf("pid %d is still listening on %s after 5s", st.PID, addr)}
}

// answers reports whether anything accepts a connection on addr.
func answers(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// warnIfNoUpstream says so when the running proxyhop can only go direct: on a
// network that requires a proxy, every connection then fails, and apps blame
// the proxy's credentials instead.
func warnIfNoUpstream(st runningStatus) {
	switch {
	case st.Config == nil:
		fmt.Fprintln(os.Stderr, "warning: proxyhop is running without a config file, so everything goes direct.")
		fmt.Fprintln(os.Stderr, "         If this network requires a proxy: proxyhop init, set its address, proxyhop restart")
	case len(st.Profiles) == 0:
		fmt.Fprintf(os.Stderr, "warning: %s has no profiles, so everything goes direct.\n", *st.Config)
	}
}

func lastLines(file string, n int) string {
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return strings.Join(lines, "\n")
}
