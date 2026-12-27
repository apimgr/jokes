//go:build windows

package update

import "os"

func openStagedNoFollow(path string) (*os.File, error) { return os.Open(path) }
