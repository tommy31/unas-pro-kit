// Command unas-kitd answers the iSCSI calls of the UniFi Drive web UI.
//
// It lists the LUNs and host groups from the live LIO configuration, applies
// the changes of the allowed roles, and refuses every other call with 501.
// Under ext/ it serves what Drive does not have: a script
// that adds panels to the Drive screens (CHAP of a host group, snapshots of a
// LUN) and the API of these panels. It also takes the snapshots that the
// schedule of a LUN asks for.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/health"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/iscsi"
)

// main parses the flags and runs the service until SIGINT or SIGTERM.
func main() {
	var s iscsi.Config
	flag.StringVar(&s.Addr, "listen", "127.0.0.1:16090", "loopback address to listen on")
	flag.StringVar(&s.ConfigFS, "configfs", "/sys/kernel/config/target", "LIO configuration tree to read")
	flag.StringVar(&s.PoolID, "pool-id", "", "identifier of the Drive storage pool that holds the LUN images")
	flag.StringVar(&s.WriteRoles, "write-roles", "", "comma-separated UniFi OS roles allowed to change LIO; empty keeps the service read-only")
	flag.StringVar(&s.ReadRoles, "read-roles", "owner", "comma-separated UniFi OS roles allowed to call the service from Drive")
	flag.StringVar(&s.LunDir, "lun-dir", "/mnt/iscsi", "mounted directory that holds the LUN images")
	flag.StringVar(&s.Helper, "helper", "/persistent/unas-kit/ui/lio_apply.py", "rtslib script that applies the changes")
	flag.StringVar(&s.CSIAddr, "csi-listen", "", "loopback address of the API of the Kubernetes CSI driver; empty disables it")
	flag.StringVar(&s.CSIToken, "csi-token-file", "", "private file that holds the token of the CSI driver")
	flag.StringVar(&s.CSIIQNBase, "csi-iqn-base", "iqn.2026-12.lan.unas", "IQN prefix of the targets of the Kubernetes volumes")
	flag.StringVar(&s.S3Settings, "s3-settings", "/persistent/unas-kit/settings.env", "settings file that names the shared drive, the port and the hosts of the S3 server")
	flag.StringVar(&s.S3Dir, "s3-dir", "/persistent/unas-kit/s3", "directory where s3-install.sh keeps the certificate and the key pairs of the S3 server")
	flag.StringVar(&s.SharesDir, "shares-dir", "", "directory that holds the Drive shared drives, where the backup tasks copy the LUNs; empty names the one of the pool of -pool-id")
	flag.StringVar(&s.Throughput, "throughput-file", "", "file that keeps the iSCSI throughput of the last week across a restart; empty keeps it in memory only")
	flag.IntVar(&s.SpaceWarn, "space-warn-percent", 15, "free space of a volume, in percent, under which the pages warn")
	flag.IntVar(&s.SpaceBlock, "space-block-percent", 10, "free space of a volume, in percent, under which snapshots and backups are refused; 0 refuses nothing")
	flag.StringVar(&s.AlarmAgent, "alarm-manager", "http://127.0.0.1:11010", "internal API of the Alarm Manager of UniFi OS, told when a backup or a snapshot fails or the volume fills up; empty tells nothing")
	flag.StringVar(&s.UnifiCore, "unifi-core", "http://127.0.0.1:11081", "internal API of UniFi OS that sends the push of an alarm")
	flag.StringVar(&s.KitDir, "kit-dir", "/persistent/unas-kit", "directory of the kit on the NAS, whose modules, saved targets and versions the health check reads; empty skips the check")
	check := flag.Bool("check", false, "print what an update of UniFi OS or of Drive broke, then exit: 1 when something is broken")
	images := flag.Bool("check-images", false, "exit with 1 when a saved LUN has no image: run before the targets are restored, because LIO creates a missing image empty")
	flag.Parse()
	if *images {
		missing, err := health.MissingImages(health.NASPaths(s.KitDir).Saved)
		if err != nil {
			log.Fatalf("ERROR saved targets: %v", err)
		}
		if len(missing) > 0 {
			log.Fatalf("ERROR the targets are not restored: %d LUN images are missing (%s). LIO would create them empty and a host would get an empty disk. Check the volume of the LUNs, then see Recovery in docs/installation.md", len(missing), strings.Join(missing, ", "))
		}
		return
	}
	if *check {
		checks := s.Health().Report()
		for _, c := range checks {
			fmt.Printf("%-8s %-15s %s\n", c.State, c.ID, c.Detail)
			if c.Remedy != "" {
				fmt.Printf("         %-15s -> %s\n", "", c.Remedy)
			}
		}
		if health.Worst(checks) == health.Broken {
			os.Exit(1)
		}
		return
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := iscsi.Run(ctx, s); err != nil {
		log.Fatalf("ERROR %v", err)
	}
}
