package lio

// FindStore returns the storage object with the given name, if LIO holds it.
func FindStore(stores []Backstore, name string) *Backstore {
	for i := range stores {
		if stores[i].Name == name {
			return &stores[i]
		}
	}
	return nil
}

// FindSerial returns the storage object with the given identifier, the one
// the Drive API names a LUN by, if LIO holds it.
func FindSerial(stores []Backstore, id string) *Backstore {
	for i := range stores {
		if stores[i].Serial == id {
			return &stores[i]
		}
	}
	return nil
}

// FindTarget returns the target with the given IQN, if LIO holds it.
func FindTarget(targets []Target, iqn string) *Target {
	for i := range targets {
		if targets[i].IQN == iqn {
			return &targets[i]
		}
	}
	return nil
}
