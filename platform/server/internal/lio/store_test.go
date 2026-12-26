package lio

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// recorder keeps the changes it is asked for, and fails when told to.
type recorder struct {
	ops []string
	err error
}

// Apply records the operation.
func (r *recorder) Apply(_ context.Context, op string, _ map[string]any) error {
	r.ops = append(r.ops, op)
	return r.err
}

// TestStoreAppliesThroughItsChanger checks that a change reaches the changer
// and that its failure comes back.
func TestStoreAppliesThroughItsChanger(t *testing.T) {
	sent := &recorder{}
	s := NewStore(Reader{Root: t.TempDir()}, sent)
	if err := s.Apply(context.Background(), "create_lun", nil); err != nil || len(sent.ops) != 1 || sent.ops[0] != "create_lun" {
		t.Errorf("got %v, sent %v, want create_lun sent", err, sent.ops)
	}
	if err := NewStore(Reader{Root: t.TempDir()}, nil).Apply(context.Background(), "create_lun", nil); err == nil {
		t.Error("a store without a changer must refuse a change")
	}
	sent.err = errors.New("refused")
	if err := s.Apply(context.Background(), "delete_lun", nil); !errors.Is(err, sent.err) {
		t.Errorf("got %v, want the failure of the changer", err)
	}
}

// TestStoreStateOfAnEmptyTree checks that a LIO tree without object reads as
// an empty state, and that a tree without its iSCSI part is an error.
func TestStoreStateOfAnEmptyTree(t *testing.T) {
	root := t.TempDir()
	s := NewStore(Reader{Root: root}, &recorder{})
	if _, err := s.State(); err == nil {
		t.Error("a tree without its iSCSI part must be an error")
	}
	if err := os.Mkdir(filepath.Join(root, "iscsi"), 0o755); err != nil {
		t.Fatal(err)
	}
	state, err := s.State()
	if err != nil || len(state.Stores) != 0 || len(state.Targets) != 0 {
		t.Errorf("got %+v, %v, want an empty state", state, err)
	}
}

// TestStoreLockKeepsChangesApart checks that two holders of the lock never
// run together.
func TestStoreLockKeepsChangesApart(t *testing.T) {
	s := NewStore(Reader{Root: t.TempDir()}, &recorder{})
	var inside, crossed atomic.Int32
	var done sync.WaitGroup
	for range 50 {
		done.Go(func() {
			s.Lock()
			defer s.Unlock()
			if inside.Add(1) != 1 {
				crossed.Add(1)
			}
			inside.Add(-1)
		})
	}
	done.Wait()
	if crossed.Load() != 0 {
		t.Errorf("%d holders ran together", crossed.Load())
	}
}
