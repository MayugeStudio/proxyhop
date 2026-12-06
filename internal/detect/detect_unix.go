//go:build !windows && !darwin

package detect

import "os"

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func dnsSearchDomains() []string { return ParseResolvConf(readFile("/etc/resolv.conf")) }

func defaultGateways() []string { return ParseProcNetRoute(readFile("/proc/net/route")) }
