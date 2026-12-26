package testkit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
)

// Changer stands in for the rtslib helper: it applies each change to the
// fake configfs tree, so that the service reads back what it asked for.
type Changer struct {
	T *testing.T
	// Root is the fake configfs tree the changes are applied to.
	Root string
	// Fail names an operation that is refused; FailAfter one that is applied, then reported as failed.
	Fail, FailAfter string
	// Ops are the operations received, in order; Params those of the last one.
	Ops    []string
	Params map[string]any
}

// Apply records the change, fails if asked to, else updates the fake tree.
func (f *Changer) Apply(_ context.Context, op string, params map[string]any) error {
	f.Ops, f.Params = append(f.Ops, op), params
	if op == f.Fail {
		return errors.New("rtslib refused")
	}
	switch op {
	case "create_lun":
		name := params["name"].(string)
		store := filepath.Join(f.Root, "core", "fileio_9", name)
		Put(f.T, filepath.Join(store, "udev_path"), params["file"].(string))
		Put(f.T, filepath.Join(store, "wwn", "vpd_unit_serial"), lio.SerialPrefix+"serial-"+name)
		Put(f.T, filepath.Join(store, "attrib", "emulate_write_cache"), "1")
		for _, iqn := range params["targets"].([]string) {
			link := filepath.Join(f.Root, "iscsi", iqn, lio.PortalGroup, "lun", "lun_"+name, name)
			Put(f.T, filepath.Join(filepath.Dir(link), "alua_tg_pt_gp"), "")
			if err := os.Symlink("../../../../../../target/core/fileio_9/"+name, link); err != nil {
				f.T.Fatal(err)
			}
		}
	case "delete_lun":
		os.RemoveAll(filepath.Join(f.Root, "core", "fileio_9", params["name"].(string)))
	case "create_target":
		tpg := filepath.Join(f.Root, "iscsi", params["iqn"].(string), lio.PortalGroup)
		Put(f.T, filepath.Join(tpg, "enable"), "1")
		Put(f.T, filepath.Join(tpg, "param", "TargetAlias"), params["alias"].(string))
		Put(f.T, filepath.Join(tpg, "attrib", "authentication"), "0")
		Put(f.T, filepath.Join(tpg, "auth", "userid"), lio.UnsetAuth)
		for _, dir := range []string{"acls", filepath.Join("np", "0.0.0.0:3260")} {
			if err := os.MkdirAll(filepath.Join(tpg, dir), 0o755); err != nil {
				f.T.Fatal(err)
			}
		}
	case "delete_target":
		os.RemoveAll(filepath.Join(f.Root, "iscsi", params["iqn"].(string)))
	case "update_target":
		f.updateTarget(params)
	case "update_lun":
		f.updateLUN(params)
	case "set_chap":
		f.setCHAP(params)
	}
	if op == f.FailAfter {
		return errors.New("change applied but helper failed")
	}
	return nil
}

// storeLink returns the configfs link target of a fake storage object.
func (f *Changer) storeLink(name string) string {
	f.T.Helper()
	matches, err := filepath.Glob(filepath.Join(f.Root, "core", "fileio_*", name))
	if err != nil || len(matches) != 1 {
		f.T.Fatalf("storage object %s: found %v (%v)", name, matches, err)
	}
	return "../../../../../../target/core/" + filepath.Base(filepath.Dir(matches[0])) + "/" + name
}

// exports maps the storage objects a fake target exports to their LUN directory.
func (f *Changer) exports(iqn string) map[string]string {
	f.T.Helper()
	links, err := filepath.Glob(filepath.Join(f.Root, "iscsi", iqn, lio.PortalGroup, "lun", "lun_*", "*"))
	if err != nil {
		f.T.Fatal(err)
	}
	found := map[string]string{}
	for _, link := range links {
		if dest, err := os.Readlink(link); err == nil {
			found[filepath.Base(dest)] = filepath.Dir(link)
		}
	}
	return found
}

// setExport makes a fake target export a storage object, or stop exporting it.
func (f *Changer) setExport(iqn, name string, wanted bool) {
	f.T.Helper()
	dir, exported := f.exports(iqn)[name]
	switch {
	case exported && !wanted:
		os.RemoveAll(dir)
	case !exported && wanted:
		link := filepath.Join(f.Root, "iscsi", iqn, lio.PortalGroup, "lun", "lun_"+name, name)
		Put(f.T, filepath.Join(filepath.Dir(link), "alua_tg_pt_gp"), "")
		if err := os.Symlink(f.storeLink(name), link); err != nil {
			f.T.Fatal(err)
		}
	}
}

// updateTarget applies an update_target change to the fake tree.
func (f *Changer) updateTarget(params map[string]any) {
	f.T.Helper()
	iqn := params["iqn"].(string)
	tpg := filepath.Join(f.Root, "iscsi", iqn, lio.PortalGroup)
	if alias, ok := params["alias"].(string); ok {
		Put(f.T, filepath.Join(tpg, "param", "TargetAlias"), alias)
	}
	if enabled, ok := params["enabled"].(bool); ok {
		Put(f.T, filepath.Join(tpg, "enable"), map[bool]string{true: "1", false: "0"}[enabled])
	}
	if hosts, ok := params["initiators"].([]map[string]string); ok {
		f.setHosts(filepath.Join(tpg, "acls"), hosts)
	}
	if names, ok := params["backstores"].([]string); ok {
		for name := range f.exports(iqn) {
			f.setExport(iqn, name, slices.Contains(names, name))
		}
		for _, name := range names {
			f.setExport(iqn, name, true)
		}
	}
}

// setHosts makes the fake ACL directory hold exactly the given hosts.
func (f *Changer) setHosts(acls string, hosts []map[string]string) {
	f.T.Helper()
	entries, err := os.ReadDir(acls)
	if err != nil {
		f.T.Fatal(err)
	}
	for _, e := range entries {
		if !slices.ContainsFunc(hosts, func(h map[string]string) bool { return h["iqn"] == e.Name() }) {
			os.RemoveAll(filepath.Join(acls, e.Name()))
		}
	}
	for _, host := range hosts {
		Put(f.T, filepath.Join(acls, host["iqn"], "tag"), host["tag"])
		info := filepath.Join(acls, host["iqn"], "info")
		if _, err := os.Stat(info); err != nil {
			Put(f.T, info, lio.NoSessionPrefix+" for Initiator Endpoint: "+host["iqn"])
		}
	}
}

// updateLUN applies an update_lun change to the fake tree.
func (f *Changer) updateLUN(params map[string]any) {
	f.T.Helper()
	entries, err := os.ReadDir(filepath.Join(f.Root, "iscsi"))
	if err != nil {
		f.T.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "iqn.") {
			f.setExport(e.Name(), params["name"].(string), slices.Contains(params["targets"].([]string), e.Name()))
		}
	}
}

// setCHAP applies the change to the fake tree as LIO shows it afterwards.
func (f *Changer) setCHAP(params map[string]any) {
	tpg := filepath.Join(f.Root, "iscsi", params["iqn"].(string), lio.PortalGroup)
	required, user := "0", lio.UnsetAuth
	if params["enabled"].(bool) {
		required, user = "1", params["userid"].(string)
	}
	Put(f.T, filepath.Join(tpg, "attrib", "authentication"), required)
	Put(f.T, filepath.Join(tpg, "auth", "userid"), user)
}

// Connect marks the test host as having a session open on the test target.
func (f *Changer) Connect() {
	f.T.Helper()
	Put(f.T, filepath.Join(f.Root, "iscsi", Target, lio.PortalGroup, "acls", Host, "info"), "InitiatorName: "+Host)
}
