package update

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// VersionFile is the file of the archive that tells its release.
	VersionFile = "VERSION"
	// maxUnpackedBytes is what the files of an archive may take once unpacked.
	maxUnpackedBytes = 256 << 20
	// maxMembers is more files than a release holds.
	maxMembers = 2000
)

// kitDirs are the directories of the kit an archive may write in.
var kitDirs = []string{"units", "nginx", "ui"}

// memberAllowed reports whether an archive may hold a file of this name: a
// script, the release or the key at the root, or a file of the directories
// of the kit. The settings of the NAS, its modules and its saved targets
// are never in an archive. A name that is not in its shortest form, as one
// that climbs with "..", is refused.
func memberAllowed(name string) bool {
	if name == "" || path.Clean(name) != name || path.IsAbs(name) {
		return false
	}
	top, _, nested := strings.Cut(name, "/")
	if nested {
		return slices.Contains(kitDirs, top)
	}
	return name == VersionFile || name == KeyFile || (strings.HasSuffix(name, ".sh") && name != ".sh")
}

// unpack writes the files of a gzip tar archive under dir. Only plain files
// and directories are taken: a link, a device or a name outside the kit
// refuses the whole archive.
func unpack(archive io.Reader, dir string) error {
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return fmt.Errorf("read the archive: %w", err)
	}
	// The archive is whole when its SHA-256 is the signed one: closing its reader tells nothing more.
	defer func() { _ = gz.Close() }()
	left := int64(maxUnpackedBytes)
	members := tar.NewReader(gz)
	for count := 0; ; count++ {
		header, err := members.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
		if count >= maxMembers {
			return fmt.Errorf("the archive holds more than %d files", maxMembers)
		}
		name := strings.TrimSuffix(header.Name, "/")
		if header.Typeflag == tar.TypeDir && memberAllowed(name+"/x") {
			continue
		}
		if header.Typeflag != tar.TypeReg || !memberAllowed(name) {
			return fmt.Errorf("the archive holds %q, which is not a file of the kit", header.Name)
		}
		if header.Size > left {
			return fmt.Errorf("the archive unpacks to more than %d bytes", int64(maxUnpackedBytes))
		}
		left -= header.Size
		if err := writeMember(filepath.Join(dir, filepath.FromSlash(name)), members, header); err != nil {
			return err
		}
	}
}

// writeMember writes one file of the archive, new, with the permissions of
// a script or of a plain file.
func writeMember(target string, content io.Reader, header *tar.Header) (err error) {
	mode := os.FileMode(0o644)
	if header.Mode&0o111 != 0 {
		mode = 0o755
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("unpack %s: %w", header.Name, err)
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("unpack %s: %w", header.Name, err)
	}
	defer func() {
		if closed := file.Close(); err == nil && closed != nil {
			err = fmt.Errorf("unpack %s: %w", header.Name, closed)
		}
	}()
	if _, err := io.CopyN(file, content, header.Size); err != nil {
		return fmt.Errorf("unpack %s: %w", header.Name, err)
	}
	// The mode asked at creation is cut by the umask of the service.
	if err := file.Chmod(mode); err != nil {
		return fmt.Errorf("unpack %s: %w", header.Name, err)
	}
	return file.Sync()
}
