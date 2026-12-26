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
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/config"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/health"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/server"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/update"
)

// version is the release of the kit this binary was built from: the build sets it with -ldflags "-X main.version=...".
var version = "dev"

// main parses the flags, then checks the kit or runs the service until SIGINT or SIGTERM.
func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{ReplaceAttr: withoutTime})))
	cfg := config.Register(flag.CommandLine)
	check := flag.Bool("check", false, "print what an update of UniFi OS or of Drive broke, then exit: 1 when something is broken")
	images := flag.Bool("check-images", false, "exit with 1 when a saved LUN has no image: run before the targets are restored, because LIO creates a missing image empty")
	validate := flag.Bool("validate", false, "check the options and exit: 1 when the service would refuse to start with them")
	showVersion := flag.Bool("version", false, "print the release of the kit this binary was built from, then exit")
	install := flag.Bool("update", false, "install the release the Updates page asked for, once its signature is verified, then exit: run by unas-kit-update.service, as root")
	flag.Parse()
	if err := run(*cfg, mode{check: *check, images: *images, validate: *validate, version: *showVersion, update: *install}); err != nil {
		slog.Error("unas-kitd stopped", "err", err)
		os.Exit(1)
	}
}

// mode is what the command was asked to do in place of serving.
type mode struct {
	check, images, validate, version, update bool
}

// errBroken is the failure of -check when the kit is broken: what is broken is already printed.
var errBroken = errors.New("the kit is broken")

// run does what the flags ask: one of the checks, or the service until SIGINT or SIGTERM.
func run(cfg config.Config, m mode) error {
	cfg.Version = version
	switch {
	case m.version:
		fmt.Println(version)
		return nil
	case m.images:
		return checkImages(cfg)
	case m.check:
		if !printHealth(cfg) {
			return errBroken
		}
		return nil
	case m.validate:
		return cfg.Validate()
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if m.update {
		return installRelease(ctx, cfg)
	}
	slog.Info("starting", "version", version)
	return server.Run(ctx, cfg)
}

// installRelease installs the release the Updates page asked for, within the time an update may take.
func installRelease(ctx context.Context, s config.Config) error {
	asked, err := update.TakeRequest(update.RequestFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, update.Timeout)
	defer cancel()
	return update.OfNAS(s.KitDir, version).Run(ctx, asked)
}

// checkImages fails when a saved LUN has no image: LIO would create it empty at the restore of the targets.
func checkImages(s config.Config) error {
	missing, err := health.MissingImages(health.NASPaths(s.KitDir).Saved)
	if err != nil {
		return fmt.Errorf("saved targets: %w", err)
	}
	if len(missing) > 0 {
		return fmt.Errorf("the targets are not restored: %d LUN images are missing (%s). LIO would create them empty and a host would get an empty disk. Check the volume of the LUNs, then see Recovery in docs/installation.md", len(missing), strings.Join(missing, ", "))
	}
	return nil
}

// printHealth prints what an update of UniFi OS or of Drive broke, and reports whether nothing is broken.
func printHealth(s config.Config) bool {
	checks := health.OfNAS(s.KitDir, s.ConfigFS, s.LunDir).Report()
	for _, c := range checks {
		fmt.Printf("%-8s %-15s %s\n", c.State, c.ID, c.Detail)
		if c.Remedy != "" {
			fmt.Printf("         %-15s -> %s\n", "", c.Remedy)
		}
	}
	return health.Worst(checks) != health.Broken
}

// withoutTime drops the time of a log line: the journal of systemd stamps each line itself.
func withoutTime(groups []string, attr slog.Attr) slog.Attr {
	if attr.Key == slog.TimeKey && len(groups) == 0 {
		return slog.Attr{}
	}
	return attr
}
