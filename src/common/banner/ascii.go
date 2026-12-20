package banner

import "strings"

func startupASCII(name string) string {
	width := len(name)
	if width > 36 {
		width = 36
	}
	if width < 1 {
		width = 1
	}
	label := name
	if len(label) > width {
		label = label[:width]
	}
	return "+-" + strings.Repeat("-", width) + "-+\n| " + label + strings.Repeat(" ", width-len(label)) + " |\n+-" + strings.Repeat("-", width) + "-+"
}
