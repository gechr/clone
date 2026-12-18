package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/gechr/clog"
)

// A swap must never take another target's work or the running process with it.
func checkReplacementPaths(targets []CloneTarget) error {
	paths := make(map[string]bool, len(targets))
	for _, target := range targets {
		path, err := filepath.Abs(target.Dest)
		if err != nil {
			return err
		}
		if paths[path] {
			return fmt.Errorf("duplicate destination %s", path)
		}
		paths[path] = true
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	for path := cwd; ; path = filepath.Dir(path) {
		if paths[path] {
			return fmt.Errorf("refusing to replace working directory or ancestor %s", path)
		}
		if filepath.Dir(path) == path {
			break
		}
	}
	for path := range paths {
		for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
			if paths[parent] {
				return fmt.Errorf("overlapping destinations %s and %s", parent, path)
			}
			if filepath.Dir(parent) == parent {
				break
			}
		}
	}
	return nil
}

// Finish every checkout step on the same filesystem before moving the original.
func (c *Cloner) stageClone(
	ctx context.Context,
	update *clog.Update,
	stats *atomic.Pointer[transferStats],
) error {
	stage, stageErr := os.MkdirTemp(filepath.Dir(c.Dest), ".clone-*")
	if stageErr != nil {
		return stageErr
	}
	keep := false
	defer func() {
		if !keep {
			if cleanupErr := os.RemoveAll(stage); cleanupErr != nil {
				clog.Warn().
					Path("directory", stage).
					Str("reason", cleanupErr.Error()).
					Msg("Cleanup failed")
			}
		}
	}()

	next := *c
	next.Dest = filepath.Join(stage, "new")
	if err := next.clone(ctx, update, stats); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := os.Lstat(c.Dest)
	if c.original == nil {
		if os.IsNotExist(err) {
			return os.Rename(next.Dest, c.Dest)
		}
		if err == nil {
			return fmt.Errorf("destination appeared during clone: %s", c.Dest)
		}
	}
	if err != nil {
		return err
	}
	if !os.SameFile(c.original, current) || !isReplaceable(c.Dest) {
		return fmt.Errorf("destination changed during clone: %s", c.Dest)
	}
	backup := filepath.Join(stage, "old")
	if err := os.Rename(c.Dest, backup); err != nil {
		return err
	}
	if err := os.Rename(next.Dest, c.Dest); err != nil {
		if restoreErr := os.Rename(backup, c.Dest); restoreErr != nil {
			keep = true
			return fmt.Errorf(
				"installing clone: %w (original preserved at %s, restore failed: %w)",
				err,
				backup,
				restoreErr,
			)
		}
		return err
	}
	return nil
}
