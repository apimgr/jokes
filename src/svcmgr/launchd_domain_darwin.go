//go:build darwin

package svcmgr

import (
	"fmt"
	"os"
)

func launchdUserDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }
