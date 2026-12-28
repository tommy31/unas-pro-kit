// Package drivelog writes what happens to the LUNs and host groups into the
// System Logs of Drive. Drive knows nine iSCSI events and how to show them,
// but never writes them on a NAS where it does not serve iSCSI itself: the
// kit adds their rows to the table the System Logs page reads. The form of a
// row was read in Drive 4.7.13, and is checked against what Drive says of
// its events before the first row is written.
package drivelog

import "encoding/binary"

const (
	// eventType is the type "iscsi" of the System Logs.
	eventType = 17
	low       = 1
	medium    = 2
)

// kind is one event Drive knows how to show.
type kind struct {
	name     string
	severity int
	// text is the sentence Drive shows for the event. The kit compares it
	// with the one Drive gives before it writes.
	text string
	// data are the placeholders of the sentence, in the order of their protobuf fields.
	data []string
	// panels are the objects of the side panel, in the order of their fields.
	panels []string
}

var (
	lunCreated = kind{
		name: "LunCreatedV1", severity: low,
		text: "{user} has created a new LUN, {lun} in {storagePool}. Its LUN size is {lunSize}.",
		data: []string{"user", "lun", "storagePool", "lunSize"}, panels: []string{"performedBy", "lun"},
	}
	lunSizeChanged = kind{
		name: "LunSizeChangedV1", severity: low, text: "{user} has changed {lun}'s LUN size to: {lunSize}.",
		data: []string{"user", "lun", "lunSize"}, panels: []string{"performedBy", "lun"},
	}
	lunRemoved = kind{
		name: "LunRemovedV1", severity: medium, text: "{user} removed {lun}.",
		data: []string{"user", "lun"}, panels: []string{"performedBy", "lun"},
	}
	lunMapped = kind{
		name: "LunMappedToHostGroupV1", severity: low, text: "{lun} has been mapped to {hostGroup} by {user}.",
		data: []string{"lun", "hostGroup", "user"}, panels: []string{"performedBy", "hostGroup"},
	}
	lunUnmapped = kind{
		name: "LunUnmappedFromHostGroupV1", severity: medium, text: "{lun} has been unmapped from {hostGroup} by {user}.",
		data: []string{"lun", "hostGroup", "user"}, panels: []string{"performedBy", "hostGroup"},
	}
	groupCreated  = groupKind("HostGroupCreatedV1", low, "{user} has created a new Host Group, {hostGroup}.")
	groupEnabled  = groupKind("HostGroupEnabledV1", low, "{user} has enabled {hostGroup}.")
	groupDisabled = groupKind("HostGroupDisabledV1", medium, "{user} has disabled {hostGroup}.")
	groupDeleted  = groupKind("HostGroupDeletedV1", medium, "{user} has removed {hostGroup}.")
)

// kinds are the events the kit writes.
var kinds = []kind{
	lunCreated, lunSizeChanged, lunRemoved, lunMapped, lunUnmapped,
	groupCreated, groupEnabled, groupDisabled, groupDeleted,
}

// groupKind is an event of one host group and the user who changed it.
func groupKind(name string, severity int, text string) kind {
	return kind{
		name: name, severity: severity, text: text,
		data: []string{"user", "hostGroup"}, panels: []string{"performedBy", "hostGroup"},
	}
}

// event is one thing that happened, before it is a row.
type event struct {
	kind kind
	// texts gives each placeholder of the sentence its text.
	texts map[string]string
	// ids gives each panel the identifier of its object.
	ids map[string]string
}

// Row is one row of the System Logs of Drive.
type Row struct {
	Name     string
	Severity int
	// Data and Panel are the two protobuf messages of the event.
	Data, Panel []byte
	// AtMicro is the time of the event, in microseconds since 1970.
	AtMicro int64
}

// row encodes the event as Drive stores it. A panel whose object has no
// identifier is left out.
func (e event) row(atMicro int64) Row {
	r := Row{Name: e.kind.name, Severity: e.kind.severity, AtMicro: atMicro}
	for i, name := range e.kind.data {
		r.Data = append(r.Data, field(i+1, []byte(e.texts[name]))...)
	}
	for i, name := range e.kind.panels {
		r.Panel = append(r.Panel, field(i+1, field(1, []byte(e.ids[name])))...)
	}
	return r
}

// field encodes one protobuf field that holds bytes: a text or another
// message. An empty value is left out, as protobuf does.
func field(number int, value []byte) []byte {
	if len(value) == 0 {
		return nil
	}
	out := binary.AppendUvarint(nil, uint64(number)<<3|2)
	out = binary.AppendUvarint(out, uint64(len(value)))
	return append(out, value...)
}
