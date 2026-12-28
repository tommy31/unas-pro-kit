package drivelog

import (
	"math"
	"slices"
	"strconv"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
)

// changesOf lists what a change did to LIO, from its state before and
// after: the events in the order Drive should show them, without their author.
func changesOf(before, after lio.State) []event {
	events := groupsAdded(before.Targets, after.Targets)
	events = append(events, lunsAdded(before.Stores, after.Stores)...)
	events = append(events, mappings(before, after)...)
	for _, b := range before.Stores {
		if !slices.ContainsFunc(after.Stores, func(a lio.Backstore) bool { return a.Name == b.Name }) {
			events = append(events, lunEvent(lunRemoved, b))
		}
	}
	for _, t := range before.Targets {
		if findTarget(after.Targets, t.IQN) == nil {
			events = append(events, groupEvent(groupDeleted, t))
		}
	}
	return events
}

// groupsAdded tells the host groups a change created, enabled or disabled.
func groupsAdded(before, after []lio.Target) []event {
	var events []event
	for _, t := range after {
		was := findTarget(before, t.IQN)
		switch {
		case was == nil:
			events = append(events, groupEvent(groupCreated, t))
		case t.Enabled && !was.Enabled:
			events = append(events, groupEvent(groupEnabled, t))
		case !t.Enabled && was.Enabled:
			events = append(events, groupEvent(groupDisabled, t))
		}
	}
	return events
}

// lunsAdded tells the LUNs a change created or resized.
func lunsAdded(before, after []lio.Backstore) []event {
	var events []event
	for _, b := range after {
		i := slices.IndexFunc(before, func(a lio.Backstore) bool { return a.Name == b.Name })
		switch {
		case i < 0:
			events = append(events, lunEvent(lunCreated, b))
		case before[i].SizeBytes != b.SizeBytes:
			events = append(events, lunEvent(lunSizeChanged, b))
		}
	}
	return events
}

// mappings tells the LUNs a change gave to a host group or took from it. A
// LUN or a host group that is gone tells it by its own event.
func mappings(before, after lio.State) []event {
	var events []event
	for _, t := range after.Targets {
		was := findTarget(before.Targets, t.IQN)
		for _, name := range t.Backstores {
			if was == nil || !slices.Contains(was.Backstores, name) {
				events = append(events, mapEvent(lunMapped, name, t))
			}
		}
	}
	for _, t := range before.Targets {
		is := findTarget(after.Targets, t.IQN)
		if is == nil {
			continue
		}
		for _, name := range t.Backstores {
			kept := slices.ContainsFunc(after.Stores, func(b lio.Backstore) bool { return b.Name == name })
			if kept && !slices.Contains(is.Backstores, name) {
				events = append(events, mapEvent(lunUnmapped, name, t))
			}
		}
	}
	return events
}

// findTarget returns the target of this IQN, or nil.
func findTarget(targets []lio.Target, iqn string) *lio.Target {
	for i := range targets {
		if targets[i].IQN == iqn {
			return &targets[i]
		}
	}
	return nil
}

// lunEvent is an event of one LUN. Its size is told in GB, as the LUN pages
// do, with two decimals at most.
func lunEvent(k kind, b lio.Backstore) event {
	size := strconv.FormatFloat(math.Round(float64(b.SizeBytes)/lun.BytesPerGB*100)/100, 'f', -1, 64) + " GB"
	return event{kind: k, texts: map[string]string{"lun": b.Name, "lunSize": size}, ids: map[string]string{"lun": b.Serial}}
}

// groupEvent is an event of one host group.
func groupEvent(k kind, t lio.Target) event {
	return event{kind: k, texts: map[string]string{"hostGroup": groupName(t)}, ids: map[string]string{"hostGroup": hostgroup.ID(t.IQN)}}
}

// mapEvent is an event of one LUN and the host group that exports it.
func mapEvent(k kind, lunName string, t lio.Target) event {
	e := groupEvent(k, t)
	e.texts["lun"] = lunName
	return e
}

// groupName is the name of a host group in a sentence: the one its owner
// gave it, or its IQN when it has none, as the targets of Kubernetes volumes.
func groupName(t lio.Target) string {
	if t.Alias == "" {
		return t.IQN
	}
	return t.Alias
}
