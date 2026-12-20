// Package email embeds the default notification templates.
package email

import (
	"embed"
	"fmt"
	"io/fs"
)

// Files contains the canonical default email templates.
//
//go:embed *.txt
var Files embed.FS

// Read returns a named default email template.
func Read(name string) ([]byte, error) {
	if name == "" || !fs.ValidPath(name) || name == "." || name == ".." {
		return nil, fmt.Errorf("invalid email template name")
	}
	return Files.ReadFile(name + ".txt")
}
