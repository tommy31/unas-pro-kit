package iscsi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// interfaceJSON names one network interface a host group listens on.
type interfaceJSON struct {
	InterfaceName string `json:"interfaceName"`
}

// initiatorJSON is one host allowed in a host group.
type initiatorJSON struct {
	IQN string `json:"iqn"`
	OS  string `json:"os,omitempty"`
}

// hostGroupJSON is one host group as the Drive UI reads it: one LIO target.
type hostGroupJSON struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	TargetIQN      string          `json:"targetIqn"`
	Enabled        bool            `json:"enabled"`
	Interfaces     []interfaceJSON `json:"interfaces"`
	HostInitiators []initiatorJSON `json:"hostInitiators"`
}

// hostGroupID derives a stable, URL-safe identifier from a target IQN.
func hostGroupID(iqn string) string {
	sum := sha256.Sum256([]byte(iqn))
	return hex.EncodeToString(sum[:8])
}

// listHostGroups answers GET /api/v2/iscsi/host-groups.
func (a api) listHostGroups(w http.ResponseWriter, _ *http.Request) {
	targets, err := a.lio.Targets()
	if err != nil {
		web.InternalError(w, "read targets", err)
		return
	}
	nics, err := a.nics()
	if err != nil {
		web.InternalError(w, "read network interfaces", err)
		return
	}
	groups := []hostGroupJSON{}
	for _, t := range targets {
		groups = append(groups, toHostGroup(t, nics))
	}
	web.WriteJSON(w, http.StatusOK, map[string][]hostGroupJSON{"hostGroups": groups})
}

// toHostGroup describes one target, with the interfaces its portals listen on.
func toHostGroup(t lio.Target, nics map[string][]net.IP) hostGroupJSON {
	group := hostGroupJSON{
		ID: hostGroupID(t.IQN), Name: t.Alias, TargetIQN: t.IQN, Enabled: t.Enabled,
		Interfaces: []interfaceJSON{}, HostInitiators: []initiatorJSON{},
	}
	for _, name := range portalInterfaces(t.Portals, nics) {
		group.Interfaces = append(group.Interfaces, interfaceJSON{InterfaceName: name})
	}
	for _, i := range t.Initiators {
		group.HostInitiators = append(group.HostInitiators, initiatorJSON{IQN: i.IQN, OS: i.Tag})
	}
	return group
}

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

// systemNICs returns the addresses of every interface that is up and not loopback.
func systemNICs() (map[string][]net.IP, error) {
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

var (
	groupNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.-]{0,62}$`)
	iqnPattern       = regexp.MustCompile(`^iqn\.[0-9]{4}-[0-9]{2}\.[a-z0-9][a-z0-9.-]*(:[a-z0-9._:-]+)?$`)
	initiatorSystems = []string{"", "vmware_esxi", "windows", "windows_failover_cluster", "linux", "macos", "citrix_hypervisor", "others"}
)

// hostGroupRequest is the body of POST /host-groups.
type hostGroupRequest struct {
	Name           string          `json:"name"`
	TargetIQN      string          `json:"targetIqn"`
	LunIDs         []string        `json:"lunIds"`
	Interfaces     []interfaceJSON `json:"interfaces"`
	HostInitiators []initiatorJSON `json:"hostInitiators"`
	Enabled        bool            `json:"enabled"`
}

// activeHosts returns the hosts that have a session open on a target.
func activeHosts(t lio.Target) []string {
	hosts := []string{}
	for _, i := range t.Initiators {
		if i.Active {
			hosts = append(hosts, i.IQN)
		}
	}
	return hosts
}

// createHostGroup answers POST /host-groups: one LIO target with its hosts and LUNs.
func (wr *writer) createHostGroup(ctx context.Context, _ string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[hostGroupRequest](body)
	if err != nil {
		return nil, err
	}
	state, err := wr.lio.State()
	if err != nil {
		return nil, err
	}
	if err := checkHostGroup(in, state.Targets); err != nil {
		return nil, err
	}
	if err := wr.checkInterfaces(in.Interfaces); err != nil {
		return nil, err
	}
	hosts, err := initiatorParams(in.TargetIQN, in.HostInitiators)
	if err != nil {
		return nil, err
	}
	names, err := backstoreNames(in.LunIDs, state.Stores)
	if err != nil {
		return nil, err
	}
	params := map[string]any{"iqn": in.TargetIQN, "alias": in.Name, "enabled": in.Enabled, "backstores": names, "initiators": hosts}
	if err := wr.lio.Apply(ctx, "create_target", params); err != nil {
		return nil, err
	}
	return wr.findHostGroup(in.TargetIQN)
}

// checkHostGroup validates the name and IQN of a new host group.
func checkHostGroup(in hostGroupRequest, targets []lio.Target) error {
	if !groupNamePattern.MatchString(in.Name) {
		return web.BadRequest("name: 1 to 63 letters, digits, spaces, '_', '.' or '-', starting with a letter or digit")
	}
	if !iqnPattern.MatchString(in.TargetIQN) || len(in.TargetIQN) > 223 {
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
func (wr *writer) checkInterfaces(asked []interfaceJSON) error {
	nics, err := wr.read.nics()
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
func initiatorParams(targetIQN string, allowed []initiatorJSON) ([]map[string]string, error) {
	hosts := []map[string]string{}
	seen := map[string]bool{targetIQN: true}
	for _, i := range allowed {
		if !iqnPattern.MatchString(i.IQN) || len(i.IQN) > 223 {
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

// deleteHostGroup answers DELETE /host-groups/{id}: it removes the target, never a LUN.
func (wr *writer) deleteHostGroup(ctx context.Context, id string, _ json.RawMessage) (any, error) {
	state, err := wr.lio.State()
	if err != nil {
		return nil, err
	}
	for _, t := range state.Targets {
		if hostGroupID(t.IQN) != id {
			continue
		}
		if hosts := activeHosts(t); len(hosts) > 0 {
			return nil, web.Conflict("host group %q is in use by %s: disconnect it first", t.Alias, strings.Join(hosts, ", "))
		}
		if err := wr.lio.Apply(ctx, "delete_target", map[string]any{"iqn": t.IQN}); err != nil {
			return nil, err
		}
		return struct{}{}, nil
	}
	return nil, web.NotFound("host group")
}

// findHostGroup returns the host group the UI expects after a change.
func (wr *writer) findHostGroup(iqn string) (any, error) {
	state, err := wr.lio.State()
	if err != nil {
		return nil, err
	}
	nics, err := wr.read.nics()
	if err != nil {
		return nil, err
	}
	for _, t := range state.Targets {
		if t.IQN == iqn {
			return toHostGroup(t, nics), nil
		}
	}
	return nil, fmt.Errorf("target %s not found after the change", iqn)
}

// hostGroupPatch is the body of PATCH /host-groups/{id}. The form sends only
// the fields it changed, each with its complete new value.
type hostGroupPatch struct {
	Name           *string          `json:"name"`
	TargetIQN      *string          `json:"targetIqn"`
	LunIDs         *[]string        `json:"lunIds"`
	Interfaces     *[]interfaceJSON `json:"interfaces"`
	HostInitiators *[]initiatorJSON `json:"hostInitiators"`
	Enabled        *bool            `json:"enabled"`
}

// updateHostGroup answers PATCH /host-groups/{id}: it changes the name, the
// hosts, the LUNs or the switch of one target.
func (wr *writer) updateHostGroup(ctx context.Context, id string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[hostGroupPatch](body)
	if err != nil {
		return nil, err
	}
	state, err := wr.lio.State()
	if err != nil {
		return nil, err
	}
	for _, t := range state.Targets {
		if hostGroupID(t.IQN) != id {
			continue
		}
		params, err := wr.hostGroupChanges(in, t, state)
		if err != nil {
			return nil, err
		}
		if len(params) > 1 {
			if err := wr.lio.Apply(ctx, "update_target", params); err != nil {
				return nil, err
			}
		}
		return wr.findHostGroup(t.IQN)
	}
	return nil, web.NotFound("host group")
}

// hostGroupChanges validates a patch against its target and returns what the
// helper must change, keyed like the helper expects.
func (wr *writer) hostGroupChanges(in hostGroupPatch, t lio.Target, state lio.State) (map[string]any, error) {
	params := map[string]any{"iqn": t.IQN}
	if in.TargetIQN != nil && *in.TargetIQN != t.IQN {
		return nil, web.BadRequest("the target IQN of a host group cannot be changed: create a new host group")
	}
	if in.Interfaces != nil {
		if err := wr.checkInterfaces(*in.Interfaces); err != nil {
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
func addMembership(params map[string]any, in hostGroupPatch, t lio.Target, stores []lio.Backstore) error {
	active := activeHosts(t)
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
