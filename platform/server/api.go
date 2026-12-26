package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"sort"
)

// bytesPerGB is the unit of "quota" in the Drive UI, which counts in powers of ten.
const bytesPerGB = 1e9

// lunJSON is one LUN as the Drive UI reads it. Quota is in GB, usage in bytes.
type lunJSON struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	StoragePoolID        string   `json:"storagePoolId"`
	Quota                float64  `json:"quota"`
	BackstoreUsage       int64    `json:"backstoreUsage"`
	ProvisionType        string   `json:"provisionType"`
	DataSync             string   `json:"dataSync"`
	CompressionLevel     string   `json:"compressionLevel"`
	HostGroupIDs         []string `json:"hostGroupIds"`
	ActiveHostInitiators []string `json:"activeHostInitiators"`
}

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

// api answers the read calls of the Drive UI from the live LIO state.
type api struct {
	s3      s3Config
	lio     lioReader
	poolID  string
	nics    func() (map[string][]net.IP, error)
	extents func(ctx context.Context, path string) ([]extent, error)
	// readRoles are the UniFi OS roles that may call the service from Drive.
	readRoles []string
	// metrics serves the dashboard figures when it is set.
	metrics *metrics
	// health tells what an update of UniFi OS or of Drive broke, when it is set.
	health *health
}

// hostGroupID derives a stable, URL-safe identifier from a target IQN.
func hostGroupID(iqn string) string {
	sum := sha256.Sum256([]byte(iqn))
	return hex.EncodeToString(sum[:8])
}

// listLUNs answers GET /api/v2/iscsi/luns.
func (a api) listLUNs(w http.ResponseWriter, _ *http.Request) {
	stores, err := a.lio.backstores()
	if err != nil {
		internalError(w, "read backstores", err)
		return
	}
	targets, err := a.lio.targets()
	if err != nil {
		internalError(w, "read targets", err)
		return
	}
	luns := []lunJSON{}
	for _, b := range stores {
		luns = append(luns, toLUN(b, targets, a.poolID))
	}
	writeJSON(w, http.StatusOK, map[string][]lunJSON{"luns": luns})
}

// toLUN describes one storage object, with the host groups that export it.
func toLUN(b backstore, targets []target, poolID string) lunJSON {
	lun := lunJSON{
		ID: b.Serial, Name: b.Name, StoragePoolID: poolID,
		Quota: float64(b.SizeBytes) / bytesPerGB, BackstoreUsage: b.UsedBytes,
		ProvisionType: "thin", DataSync: "standard", CompressionLevel: "disabled",
		HostGroupIDs: []string{}, ActiveHostInitiators: []string{},
	}
	if b.UsedBytes >= b.SizeBytes {
		lun.ProvisionType = "thick"
	}
	if b.WriteCache {
		lun.DataSync = "disabled"
	}
	for _, t := range targets {
		if !contains(t.Backstores, b.Name) {
			continue
		}
		lun.HostGroupIDs = append(lun.HostGroupIDs, hostGroupID(t.IQN))
		for _, i := range t.Initiators {
			if i.Active {
				lun.ActiveHostInitiators = append(lun.ActiveHostInitiators, i.IQN)
			}
		}
	}
	return lun
}

// listHostGroups answers GET /api/v2/iscsi/host-groups.
func (a api) listHostGroups(w http.ResponseWriter, _ *http.Request) {
	targets, err := a.lio.targets()
	if err != nil {
		internalError(w, "read targets", err)
		return
	}
	nics, err := a.nics()
	if err != nil {
		internalError(w, "read network interfaces", err)
		return
	}
	groups := []hostGroupJSON{}
	for _, t := range targets {
		groups = append(groups, toHostGroup(t, nics))
	}
	writeJSON(w, http.StatusOK, map[string][]hostGroupJSON{"hostGroups": groups})
}

// toHostGroup describes one target, with the interfaces its portals listen on.
func toHostGroup(t target, nics map[string][]net.IP) hostGroupJSON {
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

// contains reports whether list holds value.
func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// internalError logs the cause and answers 500 without exposing it.
func internalError(w http.ResponseWriter, what string, err error) {
	log.Printf("ERROR %s: %v", what, err)
	writeError(w, http.StatusInternalServerError, "ErrInternal", "cannot "+what+", see the service journal")
}

// writeJSON answers with a JSON document.
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("ERROR write response: %v", err)
	}
}
