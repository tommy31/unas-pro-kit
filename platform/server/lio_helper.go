package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"
)

const helperTimeout = 60 * time.Second

// changer applies one change to LIO and saves the configuration.
type changer interface {
	apply(ctx context.Context, op string, params map[string]any) error
}

// helper runs the rtslib script, one process per change.
type helper struct{ python, script string }

// apply sends the change to the script on stdin and waits at most helperTimeout.
func (h helper) apply(ctx context.Context, op string, params map[string]any) error {
	input, err := json.Marshal(map[string]any{"op": op, "params": params})
	if err != nil {
		return fmt.Errorf("encode %s: %w", op, err)
	}
	ctx, cancel := context.WithTimeout(ctx, helperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.python, "-I", "-W", "ignore", h.script)
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		log.Printf("ERROR helper %s failed: %s", op, strings.TrimSpace(stderr.String()))
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return fmt.Errorf("%s: %w: %s", op, err, lines[len(lines)-1])
	}
	return nil
}
