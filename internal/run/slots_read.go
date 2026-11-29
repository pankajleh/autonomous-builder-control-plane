package run

import (
	"context"
	"path/filepath"
	"strconv"
)

// RunSlotDirectory answers the folder of repository's run slots as a run resolves it, abcp-ralphex-slots in its Git
// common directory (GET /v1/capacity, docs/plans/capacity-read.md). It creates nothing.
func RunSlotDirectory(ctx context.Context, repository string) (string, error) {
	common, err := gitCommonDirectory(ctx, repository)
	if err != nil {
		return "", err
	}
	return filepath.Join(common, executionSlotDirectoryName), nil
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
