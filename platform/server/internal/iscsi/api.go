package iscsi

import (
	"context"
	"net"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
)

// api answers the read calls of the Drive UI from the live LIO state.
type api struct {
	lio     lio.Reader
	poolID  string
	nics    func() (map[string][]net.IP, error)
	extents func(ctx context.Context, path string) ([]storage.Extent, error)
}
