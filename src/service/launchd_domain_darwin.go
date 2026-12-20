//go:build darwin

package service

import (
	"fmt"
	"os"
)

func launchdUserDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }
