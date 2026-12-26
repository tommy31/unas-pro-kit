package lio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

const HelperTimeout = 60 * time.Second

// Changer applies one change to LIO and saves the configuration.
type Changer interface {
	Apply(ctx context.Context, op string, params map[string]any) error
}

// Helper runs the rtslib script, one process per change.
type Helper struct{ Python, Script string }

// Apply sends the change to the script on stdin and waits at most helperTimeout.
func (h Helper) Apply(ctx context.Context, op string, params map[string]any) error {
	input, err := json.Marshal(map[string]any{"op": op, "params": params})
	if err != nil {
		return fmt.Errorf("encode %s: %w", op, err)
	}
	ctx, cancel := context.WithTimeout(ctx, HelperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.Python, "-I", "-W", "ignore", h.Script)
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		slog.Error("LIO helper failed", "op", op, "stderr", strings.TrimSpace(stderr.String()))
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return fmt.Errorf("%s: %w: %s", op, err, lines[len(lines)-1])
	}
	return nil
}
