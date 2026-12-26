package iscsi

import (
	"context"
	"net"
	"unas-kitd/internal/health"
	"unas-kitd/internal/lio"
	"unas-kitd/internal/s3"
	"unas-kitd/internal/storage"
)

// api answers the read calls of the Drive UI from the live LIO state.
type api struct {
	s3      s3.Config
	lio     lio.Reader
	poolID  string
	nics    func() (map[string][]net.IP, error)
	extents func(ctx context.Context, path string) ([]storage.Extent, error)
	// readRoles are the UniFi OS roles that may call the service from Drive.
	readRoles []string
	// metrics serves the dashboard figures when it is set.
	metrics *metrics
	// health tells what an update of UniFi OS or of Drive broke, when it is set.
	health *health.Checker
}
