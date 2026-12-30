//go:build !e2e

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"remote-agents/internal/entrypoint"
	"remote-agents/internal/laptopfiles"
	"remote-agents/internal/touchid"
)

// audioHelper is the command that records and plays for a session: the
// binary by its own name, as under r<agent>'s it would run the agent.
func audioHelper() ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locating remote-agents: %w", err)
	}
	return []string{filepath.Join(filepath.Dir(exe), entrypoint.BinaryIn(profile)), audioCommand}, nil
}

// approver asks the user at the laptop with Touch ID, or their password.
func approver() laptopfiles.Approver {
	return laptopfiles.ApproverFunc(func(ctx context.Context, reason string) error {
		err := touchid.Ask(ctx, reason)
		if e := (touchid.Error{}); errors.As(err, &e) && e.Cancelled() {
			return fmt.Errorf("%w: %v", laptopfiles.ErrDeclined, err)
		}
		return err
	})
}
