package run

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
)

// RunSlotDirectory answers the folder of repository's run slots as a run resolves it, abcp-ralphex-slots in its Git
// common directory (GET /v1/capacity, docs/plans/capacity-read.md). It creates nothing. Unlike a run's own resolution,
// it ends when ctx does: Git is killed then.
func RunSlotDirectory(ctx context.Context, repository string) (string, error) {
	common, err := commonDirectory(ctx, repository)
	if err != nil {
		return "", err
	}
	return filepath.Join(common, executionSlotDirectoryName), nil
}

// commonDirectory answers repository's Git common directory, canonical, with git rev-parse under ctx.
func commonDirectory(ctx context.Context, repository string) (string, error) {
	common, err := gitOutput(ctx, repository, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve Git common directory: %w", err)
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(repository, common)
	}
	common, err = filepath.EvalSymlinks(filepath.Clean(common))
	if err != nil {
		return "", fmt.Errorf("canonicalize Git common directory: %w", err)
	}
	return common, nil
}

// RunSlotPaths answers the files of the first slots run slots in directory: slot-0.lock and up.
func RunSlotPaths(directory string, slots int) []string {
	paths := make([]string, 0, slots)
	for index := 0; index < slots; index++ {
		paths = append(paths, runSlotPath(directory, index))
	}
	return paths
}

func runSlotPath(directory string, index int) string {
	return filepath.Join(directory, "slot-"+strconv.Itoa(index)+".lock")
}
