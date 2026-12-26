package server

import (
	"context"
	"net"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
)

// volume is what the service asks of the volume that holds the LUN images.
type volume interface {
	// Check verifies that dir can hold LUN images.
	Check(dir string) error
	// Clone creates dst as a copy of src that shares its data on disk.
	Clone(src, dst string) error
	// CloneOver gives the existing file dst the data of src.
	CloneOver(src, dst string) error
	// FreeBytes returns the space a write can still use in dir.
	FreeBytes(dir string) (int64, error)
	// TotalBytes returns the size of the volume that holds dir.
	TotalBytes(dir string) (int64, error)
}

// notifier tells the owner of the NAS that something needs attention.
type notifier interface {
	// Raise sends the event of this id, with this text.
	Raise(id, body string)
}

// silent is the notifier of a service that tells nobody.
type silent struct{}

// Raise drops the event.
func (silent) Raise(string, string) {}

// platform is the NAS as the service uses it: LIO, the volume of the LUN
// images, the owner to notify, the clock and the network interfaces. Run
// gives the real one, and the tests give their own.
type platform struct {
	// lio is the LIO tree and the lock every change takes. It is read-only
	// when it has nothing to apply the changes with.
	lio     *lio.Store
	volume  volume
	notify  notifier
	now     func() time.Time
	nics    func() (map[string][]net.IP, error)
	extents func(ctx context.Context, path string) ([]storage.Extent, error)
}
