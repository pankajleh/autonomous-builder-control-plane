//go:build !linux

package builder

import "errors"

// requireTmpfs: abcp builder runs on Linux only.
func requireTmpfs(string) error { return errors.New("abcp builder runs on Linux only") }
