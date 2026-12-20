package service

import (
	"fmt"
	"os"

	"github.com/apimgr/jokes/src/common/display"
)

func consolePrintf(format string, values ...any) {
	_, _ = fmt.Fprintf(display.NewPlainOutputWriter(os.Stdout), format, values...)
}

func consolePrintln(values ...any) {
	_, _ = fmt.Fprintln(display.NewPlainOutputWriter(os.Stdout), values...)
}
