package iscsi

import (
	"context"
	"net"
	"unas-kitd/internal/lio"
	"unas-kitd/internal/storage"
)

// api answers the read calls of the Drive UI from the live LIO state.
type api struct {
	lio     lio.Reader
	poolID  string
	nics    func() (map[string][]net.IP, error)
	extents func(ctx context.Context, path string) ([]storage.Extent, error)
}
