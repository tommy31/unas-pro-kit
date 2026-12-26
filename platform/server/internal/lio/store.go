package lio

import (
	"context"
	"fmt"
	"sync"
)

// State is what LIO holds when a change is checked.
type State struct {
	Stores  []Backstore
	Targets []Target
}

// Store is LIO as the service changes it: the configuration read from
// configfs, the changes sent to the helper, and the lock that keeps a check
// and the change it allows together. Every subject of the service shares one
// Store, so that two changes never cross.
type Store struct {
	Reader
	changer Changer
	mu      sync.Mutex
}

// NewStore returns the LIO tree read by r, changed through changer. Without
// a changer the store only reads.
func NewStore(r Reader, changer Changer) *Store {
	return &Store{Reader: r, changer: changer}
}

// Lock keeps the other changes out until Unlock. A change reads the state,
// checks it and applies under one Lock.
func (s *Store) Lock() { s.mu.Lock() }

// Unlock lets the next change in.
func (s *Store) Unlock() { s.mu.Unlock() }

// Apply sends one change to LIO. The caller holds the lock.
func (s *Store) Apply(ctx context.Context, op string, params map[string]any) error {
	if s.changer == nil {
		return fmt.Errorf("%s: this service does not change LIO", op)
	}
	return s.changer.Apply(ctx, op, params)
}

// State reads the storage objects and the targets of LIO.
func (s *Store) State() (State, error) {
	stores, err := s.Backstores()
	if err != nil {
		return State{}, err
	}
	targets, err := s.Targets()
	return State{Stores: stores, Targets: targets}, err
}
