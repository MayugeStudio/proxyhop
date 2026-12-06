//go:build darwin

package detect

import (
	"context"
	"os/exec"
	"time"
)

func run(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func dnsSearchDomains() []string { return ParseScutilDNS(run("scutil", "--dns")) }

func defaultGateways() []string { return ParseMacOSRouteGet(run("route", "-n", "get", "default")) }
