package hostgroup

import (
	"net"
	"sort"
)

// portalInterfaces returns the sorted interfaces reached by the portals: all
// of them for a wildcard portal, else those that own a portal address.
func portalInterfaces(portals []string, nics map[string][]net.IP) []string {
	names := []string{}
	for name, ips := range nics {
		if listensOn(portals, ips) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// listensOn reports whether one portal is a wildcard or one of the given addresses.
func listensOn(portals []string, ips []net.IP) bool {
	for _, portal := range portals {
		host, _, err := net.SplitHostPort(portal)
		if err != nil {
			continue
		}
		addr := net.ParseIP(host)
		if addr == nil {
			continue
		}
		if addr.IsUnspecified() {
			return true
		}
		for _, ip := range ips {
			if ip.Equal(addr) {
				return true
			}
		}
	}
	return false
}

// SystemNICs returns the addresses of every interface that is up and not loopback.
func SystemNICs() (map[string][]net.IP, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	nics := map[string][]net.IP{}
	for _, nic := range interfaces {
		if nic.Flags&net.FlagUp == 0 || nic.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := nic.Addrs()
		if err != nil {
			return nil, err
		}
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.IsGlobalUnicast() {
				nics[nic.Name] = append(nics[nic.Name], ipNet.IP)
			}
		}
	}
	return nics, nil
}
