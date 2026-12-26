// Package hostgroup manages the host groups of the Drive UI. A host group is
// one LIO target: the hosts it allows, the LUNs it exports, the switch that
// enables it and its CHAP setting.
package hostgroup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strings"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Interface names one network interface a host group listens on.
type Interface struct {
	InterfaceName string `json:"interfaceName"`
}

// Initiator is one host allowed in a host group.
type Initiator struct {
	IQN string `json:"iqn"`
	OS  string `json:"os,omitempty"`
}

// HostGroup is one host group as the Drive UI reads it: one LIO target.
type HostGroup struct {
	ID             string      `json:"id"`
	Name           string      `json:"name"`
	TargetIQN      string      `json:"targetIqn"`
	Enabled        bool        `json:"enabled"`
	Interfaces     []Interface `json:"interfaces"`
	HostInitiators []Initiator `json:"hostInitiators"`
}

// Request is the body of POST /host-groups.
type Request struct {
	Name           string      `json:"name"`
	TargetIQN      string      `json:"targetIqn"`
	LunIDs         []string    `json:"lunIds"`
	Interfaces     []Interface `json:"interfaces"`
	HostInitiators []Initiator `json:"hostInitiators"`
	Enabled        bool        `json:"enabled"`
}

// Patch is the body of PATCH /host-groups/{id}. The form sends only
// the fields it changed, each with its complete new value.
type Patch struct {
	Name           *string      `json:"name"`
	TargetIQN      *string      `json:"targetIqn"`
	LunIDs         *[]string    `json:"lunIds"`
	Interfaces     *[]Interface `json:"interfaces"`
	HostInitiators *[]Initiator `json:"hostInitiators"`
	Enabled        *bool        `json:"enabled"`
}

// ID derives a stable, URL-safe identifier from a target IQN.
func ID(iqn string) string {
	sum := sha256.Sum256([]byte(iqn))
	return hex.EncodeToString(sum[:8])
}

// ActiveHosts returns the hosts that have a session open on a target.
func ActiveHosts(t lio.Target) []string {
	hosts := []string{}
	for _, i := range t.Initiators {
		if i.Active {
			hosts = append(hosts, i.IQN)
		}
	}
	return hosts
}

// Service reads and changes the host groups. A change checks LIO and applies
// under the lock of the store, which the caller holds.
type Service struct {
	LIO *lio.Store
	// NICs returns the addresses of the interfaces the NAS serves iSCSI on.
	NICs func() (map[string][]net.IP, error)
}

// List returns every host group.
func (s *Service) List() ([]HostGroup, error) {
	targets, err := s.LIO.Targets()
	if err != nil {
		return nil, fmt.Errorf("read targets: %w", err)
	}
	nics, err := s.NICs()
	if err != nil {
		return nil, fmt.Errorf("read network interfaces: %w", err)
	}
	groups := []HostGroup{}
	for _, t := range targets {
		groups = append(groups, toHostGroup(t, nics))
	}
	return groups, nil
}

// Create makes one LIO target with its hosts and LUNs.
func (s *Service) Create(ctx context.Context, in Request) (HostGroup, error) {
	state, err := s.LIO.State()
	if err != nil {
		return HostGroup{}, err
	}
	if err := checkNew(in, state.Targets); err != nil {
		return HostGroup{}, err
	}
	if err := s.checkInterfaces(in.Interfaces); err != nil {
		return HostGroup{}, err
	}
	hosts, err := initiatorParams(in.TargetIQN, in.HostInitiators)
	if err != nil {
		return HostGroup{}, err
	}
	names, err := backstoreNames(in.LunIDs, state.Stores)
	if err != nil {
		return HostGroup{}, err
	}
	params := map[string]any{"iqn": in.TargetIQN, "alias": in.Name, "enabled": in.Enabled, "backstores": names, "initiators": hosts}
	if err := s.LIO.Apply(ctx, "create_target", params); err != nil {
		return HostGroup{}, err
	}
	return s.find(in.TargetIQN)
}

// Delete removes the target of a host group, never a LUN, and refuses while
// a host is connected.
func (s *Service) Delete(ctx context.Context, id string) error {
	state, err := s.LIO.State()
	if err != nil {
		return err
	}
	for _, t := range state.Targets {
		if ID(t.IQN) != id {
			continue
		}
		if hosts := ActiveHosts(t); len(hosts) > 0 {
			return web.Conflict("host group %q is in use by %s: disconnect it first", t.Alias, strings.Join(hosts, ", "))
		}
		return s.LIO.Apply(ctx, "delete_target", map[string]any{"iqn": t.IQN})
	}
	return web.NotFound("host group")
}

// Update changes the name, the hosts, the LUNs or the switch of one target.
func (s *Service) Update(ctx context.Context, id string, in Patch) (HostGroup, error) {
	state, err := s.LIO.State()
	if err != nil {
		return HostGroup{}, err
	}
	for _, t := range state.Targets {
		if ID(t.IQN) != id {
			continue
		}
		params, err := s.changes(in, t, state)
		if err != nil {
			return HostGroup{}, err
		}
		if len(params) > 1 {
			if err := s.LIO.Apply(ctx, "update_target", params); err != nil {
				return HostGroup{}, err
			}
		}
		return s.find(t.IQN)
	}
	return HostGroup{}, web.NotFound("host group")
}

// find returns the host group the UI expects after a change.
func (s *Service) find(iqn string) (HostGroup, error) {
	state, err := s.LIO.State()
	if err != nil {
		return HostGroup{}, err
	}
	nics, err := s.NICs()
	if err != nil {
		return HostGroup{}, err
	}
	for _, t := range state.Targets {
		if t.IQN == iqn {
			return toHostGroup(t, nics), nil
		}
	}
	return HostGroup{}, fmt.Errorf("target %s not found after the change", iqn)
}

// toHostGroup describes one target, with the interfaces its portals listen on.
func toHostGroup(t lio.Target, nics map[string][]net.IP) HostGroup {
	group := HostGroup{
		ID: ID(t.IQN), Name: t.Alias, TargetIQN: t.IQN, Enabled: t.Enabled,
		Interfaces: []Interface{}, HostInitiators: []Initiator{},
	}
	for _, name := range portalInterfaces(t.Portals, nics) {
		group.Interfaces = append(group.Interfaces, Interface{InterfaceName: name})
	}
	for _, i := range t.Initiators {
		group.HostInitiators = append(group.HostInitiators, Initiator{IQN: i.IQN, OS: i.Tag})
	}
	return group
}
