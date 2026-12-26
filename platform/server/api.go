package main

import (
	"context"
	"net"
)

// api answers the read calls of the Drive UI from the live LIO state.
type api struct {
	s3      s3Config
	lio     lioReader
	poolID  string
	nics    func() (map[string][]net.IP, error)
	extents func(ctx context.Context, path string) ([]extent, error)
	// readRoles are the UniFi OS roles that may call the service from Drive.
	readRoles []string
	// metrics serves the dashboard figures when it is set.
	metrics *metrics
	// health tells what an update of UniFi OS or of Drive broke, when it is set.
	health *health
}

// contains reports whether list holds value.
func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
