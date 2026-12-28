package drivelog

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	// The database of Drive, as Drive itself reaches it: UniFi OS trusts the loopback.
	dbHost = "127.0.0.1"
	dbRole = "unifi-drive"
	dbName = "unifi-drive"
	// QueryTimeout is how long one call of psql may take.
	QueryTimeout = 10 * time.Second
)

var (
	eventNamePattern = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	uuidPattern      = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	poolNumber       = regexp.MustCompile(`^[0-9]{1,4}$`)
)

// Postgres reaches the database of Drive with psql, one process per call.
// It adds rows to the System Logs and reads the number of a storage pool:
// it never changes nor removes a row.
type Postgres struct {
	// Bin is the psql of the NAS.
	Bin string
}

// run sends one statement to psql on its standard input and returns what it prints.
func (p Postgres) run(ctx context.Context, sql string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, QueryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Bin, "-X", "-q", "-A", "-t", "-w", "-v", "ON_ERROR_STOP=1",
		"-h", dbHost, "-U", dbRole, "-d", dbName, "-f", "-")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "PGCONNECT_TIMEOUT=5"}
	cmd.Stdin = strings.NewReader(sql)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return "", fmt.Errorf("psql: %w: %s", err, lines[len(lines)-1])
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Write adds the rows to the System Logs of Drive, all of them or none. A
// value reaches the statement as a number or as hexadecimal digits only.
func (p Postgres) Write(ctx context.Context, rows []Row) error {
	values := make([]string, 0, len(rows))
	for _, r := range rows {
		if !eventNamePattern.MatchString(r.Name) {
			return fmt.Errorf("event name %.40q is not one Drive could know", r.Name)
		}
		values = append(values, fmt.Sprintf(
			"(timestamptz 'epoch' + %d * interval '1 microsecond', %d, %d, '%s', decode('%s', 'hex'), decode('%s', 'hex'))",
			r.AtMicro, eventType, r.Severity, r.Name, hex.EncodeToString(r.Data), hex.EncodeToString(r.Panel)))
	}
	if len(values) == 0 {
		return nil
	}
	_, err := p.run(ctx, "insert into system_events (created_at, event_type, severity, event_name, data, panel_data) values\n"+
		strings.Join(values, ",\n")+";\n")
	return err
}

// PoolName returns the name Drive shows for the storage pool of this identifier.
func (p Postgres) PoolName(ctx context.Context, id string) (string, error) {
	if !uuidPattern.MatchString(id) {
		return "", fmt.Errorf("storage pool %.40q is not an identifier of Drive", id)
	}
	number, err := p.run(ctx, "select number from storage_pools where id = '"+id+"';\n")
	if err != nil {
		return "", err
	}
	if !poolNumber.MatchString(number) {
		return "", fmt.Errorf("storage pool %s is unknown to Drive", id)
	}
	return "Storage Pool " + number, nil
}
