package lio_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// TestBackstoresReadsStorageObject checks every field read for a LUN image.
func TestBackstoresReadsStorageObject(t *testing.T) {
	stores, err := lio.Reader{Root: testkit.FakeLIO(t)}.Backstores()
	if err != nil {
		t.Fatal(err)
	}
	if len(stores) != 1 {
		t.Fatalf("got %d backstores, want 1", len(stores))
	}
	b := stores[0]
	if b.Name != "vm1" || b.Serial != testkit.Serial || b.SizeBytes != testkit.ImageSize || b.UsedBytes != 0 || b.WriteCache {
		t.Errorf("unexpected backstore %+v", b)
	}
}

// TestTargetsReadsPortalGroup checks every field read for a target.
func TestTargetsReadsPortalGroup(t *testing.T) {
	targets, err := lio.Reader{Root: testkit.FakeLIO(t)}.Targets()
	if err != nil {
		t.Fatal(err)
	}
	want := []lio.Target{{
		IQN: testkit.Target, Alias: "VM hosts", Enabled: true,
		Portals: []string{"0.0.0.0:3260"}, Backstores: []string{"vm1"},
		Initiators: []lio.Initiator{{IQN: testkit.Host, Tag: "linux", Active: false}},
	}}
	if !cmp.Equal(targets, want) {
		t.Errorf("got %+v\nwant %+v", targets, want)
	}
}

// TestLIOReadFailures checks that a broken tree is an error, never a partial list.
func TestLIOReadFailures(t *testing.T) {
	store := filepath.Join("core", "fileio_0", "vm1")
	tpg := filepath.Join("iscsi", testkit.Target, lio.PortalGroup)
	cases := map[string]func(t *testing.T, root string){
		"bad serial": func(t *testing.T, root string) {
			testkit.Put(t, filepath.Join(root, store, "wwn", "vpd_unit_serial"), "garbage")
		},
		"no cache flag": func(t *testing.T, root string) {
			os.Remove(filepath.Join(root, store, "attrib", "emulate_write_cache"))
		},
		"no image": func(t *testing.T, root string) {
			testkit.Put(t, filepath.Join(root, store, "udev_path"), "/nonexistent.img")
		},
		"no enable":   func(t *testing.T, root string) { os.Remove(filepath.Join(root, tpg, "enable")) },
		"no alias":    func(t *testing.T, root string) { os.Remove(filepath.Join(root, tpg, "param", "TargetAlias")) },
		"no portals":  func(t *testing.T, root string) { os.RemoveAll(filepath.Join(root, tpg, "np")) },
		"no acl tag":  func(t *testing.T, root string) { os.Remove(filepath.Join(root, tpg, "acls", testkit.Host, "tag")) },
		"no acl info": func(t *testing.T, root string) { os.Remove(filepath.Join(root, tpg, "acls", testkit.Host, "info")) },
		"no iscsi":    func(t *testing.T, root string) { os.RemoveAll(filepath.Join(root, "iscsi")) },
	}
	for name, breakTree := range cases {
		t.Run(name, func(t *testing.T) {
			root := testkit.FakeLIO(t)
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
