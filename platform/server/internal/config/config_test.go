package config

import (
	"flag"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// validConfig returns options the service accepts, on a free port.
func validConfig(t *testing.T) Config {
	t.Helper()
	return Config{Addr: "127.0.0.1:0", ConfigFS: testkit.FakeLIO(t), PoolID: testkit.Pool, ReadRoles: "owner", SpaceWarn: 15, SpaceBlock: 10}
}

// TestLoopbackAddr checks that only loopback IP addresses are accepted.
func TestLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:16090": true, "[::1]:16090": true, "0.0.0.0:16090": false,
		"192.168.1.106:16090": false, "localhost:16090": false, "no-port": false,
	}
	for addr, ok := range cases {
		if err := loopbackAddr(addr); (err == nil) != ok {
			t.Errorf("loopbackAddr(%q) error = %v, want ok = %v", addr, err, ok)
		}
	}
}

// TestValidateRejectsBadOptions checks every option the service refuses to start with.
func TestValidateRejectsBadOptions(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plain-file")
	testkit.Put(t, file, "x")
	if err := validConfig(t).Validate(); err != nil {
		t.Fatalf("valid options refused: %v", err)
	}
	cases := map[string]func(c *Config){
		"not loopback":            func(c *Config) { c.Addr = "0.0.0.0:16090" },
		"no reader role":          func(c *Config) { c.ReadRoles = "" },
		"writer that cannot read": func(c *Config) { c.WriteRoles = "admin" },
		"pool id not a UUID":      func(c *Config) { c.PoolID = "../etc" },
		"configfs missing":        func(c *Config) { c.ConfigFS = filepath.Join(file, "missing") },
		"configfs not a dir":      func(c *Config) { c.ConfigFS = file },
		"blocks before it warns":  func(c *Config) { c.SpaceWarn, c.SpaceBlock = 10, 15 },
		"negative reserve":        func(c *Config) { c.SpaceBlock = -1 },
		"warns above 90 percent":  func(c *Config) { c.SpaceWarn = 95 },
	}
	for name, breakOptions := range cases {
		c := validConfig(t)
		breakOptions(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, reserve := range [][2]int{{0, 0}, {90, 90}} {
		c := validConfig(t)
		c.SpaceWarn, c.SpaceBlock = reserve[0], reserve[1]
		if err := c.Validate(); err != nil {
			t.Errorf("reserve %v refused: %v", reserve, err)
		}
	}
}

// TestValidateOfAServiceThatWrites checks the options needed once the service changes LIO.
func TestValidateOfAServiceThatWrites(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "lio_apply.py")
	testkit.Put(t, helper, "")
	base := validConfig(t)
	base.WriteRoles, base.LunDir, base.Helper = "owner", t.TempDir(), helper
	if err := base.Validate(); err != nil || !base.Writes() {
		t.Fatalf("valid options of a service that writes: %v, writes %t", err, base.Writes())
	}
	csi := base
	csi.WriteRoles, csi.CSIAddr, csi.CSIIQNBase = "", "127.0.0.1:0", "iqn.2026-12.lan.unas"
	if err := csi.Validate(); err != nil || !csi.Writes() {
		t.Fatalf("valid options of the CSI API alone: %v, writes %t", err, csi.Writes())
	}
	cases := map[string]func(c *Config){
		"no LUN directory":    func(c *Config) { c.LunDir = helper },
		"no helper":           func(c *Config) { c.Helper = c.LunDir },
		"CSI not on loopback": func(c *Config) { c.CSIAddr = "0.0.0.0:16091" },
		"CSI with a bad IQN":  func(c *Config) { c.CSIIQNBase = "unas" },
	}
	for name, breakOptions := range cases {
		c := csi
		breakOptions(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if validConfig(t).Writes() {
		t.Error("a service without a writer role nor the CSI API must not write")
	}
}

// TestSharedDrivesDirectory checks that the shared drives are looked for in
// the pool of the service, unless the options name another directory.
func TestSharedDrivesDirectory(t *testing.T) {
	if got := (Config{PoolID: testkit.Pool}).SharedDrives(); got != "/volume/"+testkit.Pool+"/.srv/.unifi-drive" {
		t.Errorf("got %s, want the directory of Drive in the pool", got)
	}
	if got := (Config{PoolID: testkit.Pool, SharesDir: "/elsewhere"}).SharedDrives(); got != "/elsewhere" {
		t.Errorf("got %s, want the directory of the options", got)
	}
}

// TestRegisterGivesTheDefaultsOfTheNAS checks that the flags fill the options, and that the roles are split.
func TestRegisterGivesTheDefaultsOfTheNAS(t *testing.T) {
	flags := flag.NewFlagSet("unas-kitd", flag.ContinueOnError)
	c := Register(flags)
	if err := flags.Parse([]string{"-pool-id", testkit.Pool, "-write-roles", "owner,admin"}); err != nil {
		t.Fatal(err)
	}
	if c.Addr != "127.0.0.1:16090" || c.LunDir != "/mnt/iscsi" || c.ReadRoles != "owner" || c.SpaceWarn != 15 || c.SpaceBlock != 10 || c.PoolID != testkit.Pool {
		t.Errorf("got %+v", *c)
	}
	if got := strings.Join(Roles(c.WriteRoles), "+"); got != "owner+admin" || Roles("") != nil {
		t.Errorf("roles: got %q and %v", got, Roles(""))
	}
}
