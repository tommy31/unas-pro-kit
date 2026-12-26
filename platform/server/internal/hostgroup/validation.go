package hostgroup

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

var (
	groupNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.-]{0,62}$`)
	// IQNPattern is the form of the IQN of a target or of a host.
	IQNPattern       = regexp.MustCompile(`^iqn\.[0-9]{4}-[0-9]{2}\.[a-z0-9][a-z0-9.-]*(:[a-z0-9._:-]+)?$`)
	initiatorSystems = []string{"", "vmware_esxi", "windows", "windows_failover_cluster", "linux", "macos", "citrix_hypervisor", "others"}
)

// checkNew validates the name and IQN of a new host group.
func checkNew(in Request, targets []lio.Target) error {
	if !groupNamePattern.MatchString(in.Name) {
		return web.BadRequest("name: 1 to 63 letters, digits, spaces, '_', '.' or '-', starting with a letter or digit")
	}
	if !IQNPattern.MatchString(in.TargetIQN) || len(in.TargetIQN) > 223 {
		return web.BadRequest("target IQN must look like iqn.2026-12.lan.unas:name, in lower case")
	}
	for _, t := range targets {
		if t.IQN == in.TargetIQN {
			return web.Conflict("target %s already exists", in.TargetIQN)
		}
		if t.Alias == in.Name {
			return web.Conflict("a host group named %q already exists", in.Name)
		}
	}
	return nil
}

// checkInterfaces accepts only the full set of connected interfaces: every
// target listens on all addresses, so a subset cannot be honoured.
func (s *Service) checkInterfaces(asked []Interface) error {
	nics, err := s.NICs()
	if err != nil {
		return err
	}
	want := []string{}
	for name := range nics {
		want = append(want, name)
	}
	got := []string{}
	for _, i := range asked {
		got = append(got, i.InterfaceName)
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		return web.BadRequest("this NAS serves iSCSI on all its connected interfaces: select exactly %s", strings.Join(want, ", "))
	}
	return nil
}

// initiatorParams validates the hosts allowed on a target and returns them for the helper.
func initiatorParams(targetIQN string, allowed []Initiator) ([]map[string]string, error) {
	hosts := []map[string]string{}
	seen := map[string]bool{targetIQN: true}
	for _, i := range allowed {
		if !IQNPattern.MatchString(i.IQN) || len(i.IQN) > 223 {
			return nil, web.BadRequest("host IQN %.60q must look like iqn.2026-12.lan.host:name, in lower case", i.IQN)
		}
		if seen[i.IQN] {
			return nil, web.BadRequest("host IQN %s is used twice", i.IQN)
		}
		if !slices.Contains(initiatorSystems, i.OS) {
			return nil, web.BadRequest("unknown operating system %.40q", i.OS)
		}
		seen[i.IQN] = true
		hosts = append(hosts, map[string]string{"iqn": i.IQN, "tag": i.OS})
	}
	return hosts, nil
}

// backstoreNames resolves LUN identifiers to the name of their storage object, each once.
func backstoreNames(ids []string, stores []lio.Backstore) ([]string, error) {
	names := []string{}
	for _, id := range ids {
		found := false
		for _, b := range stores {
			if b.Serial != id {
				continue
			}
			found = true
			if !slices.Contains(names, b.Name) {
				names = append(names, b.Name)
			}
		}
		if !found {
			return nil, web.BadRequest("unknown LUN %.40q", id)
		}
	}
	return names, nil
}

// changes validates a patch against its target and returns what the
// helper must change, keyed like the helper expects.
func (s *Service) changes(in Patch, t lio.Target, state lio.State) (map[string]any, error) {
	params := map[string]any{"iqn": t.IQN}
	if in.TargetIQN != nil && *in.TargetIQN != t.IQN {
		return nil, web.BadRequest("the target IQN of a host group cannot be changed: create a new host group")
	}
	if in.Interfaces != nil {
		if err := s.checkInterfaces(*in.Interfaces); err != nil {
			return nil, err
		}
	}
	if in.Name != nil && *in.Name != t.Alias {
		if err := checkRename(*in.Name, state.Targets); err != nil {
			return nil, err
		}
		params["alias"] = *in.Name
	}
	if err := addMembership(params, in, t, state.Stores); err != nil {
		return nil, err
	}
	return params, nil
}

// checkRename validates a new host group name, which no other group may hold.
func checkRename(name string, targets []lio.Target) error {
	if !groupNamePattern.MatchString(name) {
		return web.BadRequest("name: 1 to 63 letters, digits, spaces, '_', '.' or '-', starting with a letter or digit")
	}
	for _, t := range targets {
		if t.Alias == name {
			return web.Conflict("a host group named %q already exists", name)
		}
	}
	return nil
}

// addMembership adds to params the hosts, LUNs and switch a patch asks for,
// and refuses whatever would cut off a host that is connected.
func addMembership(params map[string]any, in Patch, t lio.Target, stores []lio.Backstore) error {
	active := ActiveHosts(t)
	if in.HostInitiators != nil {
		hosts, err := initiatorParams(t.IQN, *in.HostInitiators)
		if err != nil {
			return err
		}
		for _, iqn := range active {
			if !listsHost(hosts, iqn) {
				return web.Conflict("host %s is connected: disconnect it before removing it", iqn)
			}
		}
		params["initiators"] = hosts
	}
	if in.LunIDs != nil {
		names, err := backstoreNames(*in.LunIDs, stores)
		if err != nil {
			return err
		}
		for _, name := range t.Backstores {
			if !slices.Contains(names, name) && len(active) > 0 {
				return web.Conflict("LUN %q is in use by %s: disconnect it first", name, strings.Join(active, ", "))
			}
		}
		params["backstores"] = names
	}
	if in.Enabled != nil && *in.Enabled != t.Enabled {
		if !*in.Enabled && len(active) > 0 {
			return web.Conflict("host group %q is in use by %s: disconnect it first", t.Alias, strings.Join(active, ", "))
		}
		params["enabled"] = *in.Enabled
	}
	return nil
}

// listsHost reports whether a validated host list allows the given IQN.
func listsHost(hosts []map[string]string, iqn string) bool {
	for _, host := range hosts {
		if host["iqn"] == iqn {
			return true
		}
	}
	return false
}
