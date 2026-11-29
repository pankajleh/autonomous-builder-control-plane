//go:build !linux

package builder

import (
	"errors"
	"os"
)

// abcp builder runs on Linux only; elsewhere the build's files are never read.

var errLinuxOnly = errors.New("abcp builder reads a build's files on Linux only")

func openFolderBeneath(string, ...string) (*os.File, error)   { return nil, errLinuxOnly }
func openFolderAt(*os.File, string) (*os.File, error)         { return nil, errLinuxOnly }
func openRegularAt(*os.File, string) (*os.File, int64, error) { return nil, 0, errLinuxOnly }
