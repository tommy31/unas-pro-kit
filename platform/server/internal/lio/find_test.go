package lio

import "testing"

// TestFindByNameSerialAndIQN checks the three lookups, and that an unknown key finds nothing.
func TestFindByNameSerialAndIQN(t *testing.T) {
	stores := []Backstore{{Name: "a", Serial: "1"}, {Name: "b", Serial: "2"}}
	targets := []Target{{IQN: "iqn.2026-12.lan.unas:a"}, {IQN: "iqn.2026-12.lan.unas:b"}}
	if b := FindSerial(stores, "2"); b == nil || b.Name != "b" {
		t.Errorf("FindSerial: %+v, want b", b)
	}
	if b := FindStore(stores, "a"); b == nil || b.Serial != "1" {
		t.Errorf("FindStore: %+v, want a", b)
	}
	if found := FindTarget(targets, "iqn.2026-12.lan.unas:b"); found == nil || found != &targets[1] {
		t.Errorf("FindTarget: %+v, want the second target itself", found)
	}
	if FindSerial(stores, "3") != nil || FindStore(stores, "c") != nil || FindTarget(targets, "iqn.other") != nil {
		t.Error("an unknown key found something")
	}
}
