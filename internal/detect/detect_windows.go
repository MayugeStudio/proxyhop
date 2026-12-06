//go:build windows

package detect

import (
	"golang.org/x/sys/windows/registry"
)

// Read from the registry rather than parsing `ipconfig /all`: ipconfig's field
// labels are localised, so parsing them breaks on any non-English Windows.
const interfacesKey = `SYSTEM\CurrentControlSet\Services\Tcpip\Parameters\Interfaces`

func interfaceValues(names ...string) []string {
	root, err := registry.OpenKey(registry.LOCAL_MACHINE, interfacesKey,
		registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer root.Close()
	subkeys, err := root.ReadSubKeyNames(0)
	if err != nil {
		return nil
	}
	var found []string
	for _, sub := range subkeys {
		iface, err := registry.OpenKey(root, sub, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		for _, name := range names {
			if values, _, err := iface.GetStringsValue(name); err == nil {
				found = append(found, values...)
			} else if value, _, err := iface.GetStringValue(name); err == nil {
				found = append(found, value)
			}
		}
		iface.Close()
	}
	var out []string
	for _, v := range found {
		if v != "" {
			out = append(out, v)
		}
	}
	return dedupe(out)
}

func dnsSearchDomains() []string { return interfaceValues("DhcpDomain", "Domain") }

func defaultGateways() []string {
	var out []string
	for _, g := range interfaceValues("DhcpDefaultGateway", "DefaultGateway") {
		if g != "0.0.0.0" {
			out = append(out, g)
		}
	}
	return out
}
