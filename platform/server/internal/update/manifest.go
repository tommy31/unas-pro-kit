package update

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ManifestFile lists the files of the kit a release holds, one path a line.
// What a release no longer lists is what the release before leaves behind.
// It is under ui/ and not at the root: the releases up to v0.3.2 refuse an
// archive with a file at its root they do not know.
const ManifestFile = "ui/MANIFEST"

// maxManifestBytes is more than the names of the files of a release take.
const maxManifestBytes = 256 << 10

// readManifest returns the files a manifest lists. A manifest is never
// trusted for a name: each one must be a file an archive may hold, once.
func readManifest(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxManifestBytes {
		return nil, fmt.Errorf("the manifest %s is over %d bytes", path, maxManifestBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	names := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	for i, name := range names {
		if !memberAllowed(name) {
			return nil, fmt.Errorf("the manifest %s lists %.64q, which is not a file of the kit", path, name)
		}
		if slices.Contains(names[:i], name) {
			return nil, fmt.Errorf("the manifest %s lists %s twice", path, name)
		}
	}
	return names, nil
}

// listed returns the files the manifest of an unpacked release lists, and
// refuses a release whose manifest is not exactly its files: a file it does
// not list would never be removed, and one it lists without holding would
// be taken for a file of the kit.
func listed(files string) ([]string, error) {
	names, err := readManifest(filepath.Join(files, filepath.FromSlash(ManifestFile)))
	if err != nil {
		return nil, fmt.Errorf("the archive has no manifest it can be checked with: %w", err)
	}
	var held []string
	err = filepath.WalkDir(files, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(files, path)
		held = append(held, filepath.ToSlash(name))
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read the archive: %w", err)
	}
	for _, name := range held {
		if !slices.Contains(names, name) {
			return nil, fmt.Errorf("the archive holds %s, which its manifest does not list", name)
		}
	}
	if len(held) != len(names) {
		return nil, errors.New("the manifest of the archive lists files the archive does not hold")
	}
	return names, nil
}

// leaving returns the files of the kit installed in dir that a release no
// longer lists. A kit installed before the manifest existed leaves nothing.
func leaving(dir string, next []string) ([]string, error) {
	now, err := readManifest(filepath.Join(dir, filepath.FromSlash(ManifestFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the manifest of the kit installed cannot be used: %w", err)
	}
	var gone []string
	for _, name := range now {
		if !slices.Contains(next, name) {
			gone = append(gone, name)
		}
	}
	return gone, nil
}
