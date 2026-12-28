package update

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// swap puts the files of a release in the directory of the kit and keeps
// what they replace, so that the release before can be put back.
type swap struct {
	// dir is the directory of the kit, and previous where the replaced files are kept.
	dir, previous string
	// replaced are the files that had a version before, added those that had none.
	replaced, added []string
	// leaving are the files the release no longer lists: its installation
	// removes them, so a copy is kept to put them back.
	leaving []string
}

// keep keeps a copy of the files the release no longer lists and that are
// still there. The files stay in place: removing them is left to install.sh,
// which also removes what it installed from them.
func (s *swap) keep(names []string) error {
	for _, name := range names {
		from, kept := filepath.Join(s.dir, name), filepath.Join(s.previous, name)
		info, err := os.Lstat(from)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("keep %s: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("keep %s: what is there is not a plain file", name)
		}
		if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
			return fmt.Errorf("keep %s: %w", name, err)
		}
		if err := os.Link(from, kept); err != nil {
			return fmt.Errorf("keep %s: %w", name, err)
		}
		s.leaving = append(s.leaving, name)
	}
	return nil
}

// apply moves every file under staged to its place in the directory of the
// kit. A file is replaced in one step: the service that runs it, or the
// script that reads it, sees the old file or the new one.
func (s *swap) apply(staged string) error {
	return filepath.WalkDir(staged, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		name, err := filepath.Rel(staged, path)
		if err != nil {
			return err
		}
		return s.place(path, name)
	})
}

// place moves one file of the release to its place, after keeping the file
// it replaces.
func (s *swap) place(staged, name string) error {
	target := filepath.Join(s.dir, name)
	info, err := os.Lstat(target)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("place %s: %w", name, err)
		}
		s.added = append(s.added, name)
	case err != nil:
		return fmt.Errorf("place %s: %w", name, err)
	case !info.Mode().IsRegular():
		return fmt.Errorf("place %s: what is there is not a plain file", name)
	default:
		kept := filepath.Join(s.previous, name)
		if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
			return fmt.Errorf("keep %s: %w", name, err)
		}
		if err := os.Link(target, kept); err != nil {
			return fmt.Errorf("keep %s: %w", name, err)
		}
		s.replaced = append(s.replaced, name)
	}
	if err := os.Rename(staged, target); err != nil {
		return fmt.Errorf("place %s: %w", name, err)
	}
	return nil
}

// undo puts back every file that was replaced or removed, and removes those
// that were added. It goes on after a failure, and returns them all.
func (s *swap) undo() error {
	var failures []error
	for _, name := range s.replaced {
		if err := os.Rename(filepath.Join(s.previous, name), filepath.Join(s.dir, name)); err != nil {
			failures = append(failures, fmt.Errorf("put back %s: %w", name, err))
		}
	}
	for _, name := range s.added {
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, fmt.Errorf("remove %s: %w", name, err))
		}
	}
	for _, name := range s.leaving {
		// Still there when the installation stopped before it removed anything.
		if err := os.Link(filepath.Join(s.previous, name), filepath.Join(s.dir, name)); err != nil && !errors.Is(err, fs.ErrExist) {
			failures = append(failures, fmt.Errorf("put back %s: %w", name, err))
		}
	}
	return errors.Join(failures...)
}
