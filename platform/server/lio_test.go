package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"unas-kitd/internal/lio"
)

// TestBackstoresReadsStorageObject checks every field read for a LUN image.
func TestBackstoresReadsStorageObject(t *testing.T) {
	stores, err := lio.Reader{Root: fakeLIO(t)}.Backstores()
	if err != nil {
		t.Fatal(err)
	}
	if len(stores) != 1 {
		t.Fatalf("got %d backstores, want 1", len(stores))
	}
	b := stores[0]
	if b.Name != "vm1" || b.Serial != testSerial || b.SizeBytes != imageSize || b.UsedBytes != 0 || b.WriteCache {
		t.Errorf("unexpected backstore %+v", b)
	}
}

// TestTargetsReadsPortalGroup checks every field read for a target.
func TestTargetsReadsPortalGroup(t *testing.T) {
	targets, err := lio.Reader{Root: fakeLIO(t)}.Targets()
	if err != nil {
		t.Fatal(err)
	}
	want := []lio.Target{{
		IQN: testTarget, Alias: "VM hosts", Enabled: true,
		Portals: []string{"0.0.0.0:3260"}, Backstores: []string{"vm1"},
		Initiators: []lio.Initiator{{IQN: testHost, Tag: "linux", Active: false}},
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Errorf("got %+v\nwant %+v", targets, want)
	}
}

// TestLIOReadFailures checks that a broken tree is an error, never a partial list.
func TestLIOReadFailures(t *testing.T) {
	store := filepath.Join("core", "fileio_0", "vm1")
	tpg := filepath.Join("iscsi", testTarget, lio.PortalGroup)
	cases := map[string]func(t *testing.T, root string){
		"bad serial": func(t *testing.T, root string) {
			put(t, filepath.Join(root, store, "wwn", "vpd_unit_serial"), "garbage")
		},
		"no cache flag": func(t *testing.T, root string) {
			os.Remove(filepath.Join(root, store, "attrib", "emulate_write_cache"))
		},
		"no image":    func(t *testing.T, root string) { put(t, filepath.Join(root, store, "udev_path"), "/nonexistent.img") },
		"no enable":   func(t *testing.T, root string) { os.Remove(filepath.Join(root, tpg, "enable")) },
		"no alias":    func(t *testing.T, root string) { os.Remove(filepath.Join(root, tpg, "param", "TargetAlias")) },
		"no portals":  func(t *testing.T, root string) { os.RemoveAll(filepath.Join(root, tpg, "np")) },
		"no acl tag":  func(t *testing.T, root string) { os.Remove(filepath.Join(root, tpg, "acls", testHost, "tag")) },
		"no acl info": func(t *testing.T, root string) { os.Remove(filepath.Join(root, tpg, "acls", testHost, "info")) },
		"no iscsi":    func(t *testing.T, root string) { os.RemoveAll(filepath.Join(root, "iscsi")) },
	}
	for name, breakTree := range cases {
		t.Run(name, func(t *testing.T) {
			root := fakeLIO(t)
			breakTree(t, root)
			reader := lio.Reader{Root: root}
			_, storeErr := reader.Backstores()
			_, targetErr := reader.Targets()
			if storeErr == nil && targetErr == nil {
				t.Error("broken tree was read without error")
			}
		})
	}
}
