package app

import (
	"fmt"
	"io"
	"log"
	"os"
	"sync"

	"github.com/apimgr/jokes/src/common/display"
	"golang.org/x/term"
)

var consoleWriteMu sync.Mutex
var consoleOutputErrorMu sync.Mutex
var consoleOutputError error

type synchronizedWriter struct {
	writer io.Writer
}

func (writer synchronizedWriter) Write(value []byte) (int, error) {
	consoleWriteMu.Lock()
	defer consoleWriteMu.Unlock()
	return writer.writer.Write(value)
}

func setSynchronizedLogOutput(writer io.Writer) {
	log.SetOutput(synchronizedWriter{writer: writer})
}

func writeStartupOutput(bannerText, setupToken string) error {
	consoleWriteMu.Lock()
	defer consoleWriteMu.Unlock()
	if written, err := os.Stdout.Write([]byte(bannerText)); err != nil {
		return err
	} else if written != len(bannerText) {
		return io.ErrShortWrite
	}
	if setupToken != "" {
		line := fmt.Sprintf("Admin token (shown once): %s\n", setupToken)
		if written, err := os.Stdout.Write([]byte(line)); err != nil {
			return err
		} else if written != len(line) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func consoleWriter(destination io.Writer) io.Writer {
	if file, ok := destination.(*os.File); ok && (file == os.Stdout || file == os.Stderr) {
		terminalOutput := term.IsTerminal(int(file.Fd()))
		dumbTerminal := os.Getenv("TERM") == "dumb"
		noColor := os.Getenv("NO_COLOR") != ""
		colorEnabled := terminalOutput && !dumbTerminal && !noColor
		emojiEnabled := terminalOutput && !dumbTerminal && !noColor
		configuration := currentConfig()
		if !noColor {
			if explicit, enabled := serverColorOverride(); explicit {
				colorEnabled = terminalOutput && enabled
			} else if configuration != nil && configuration.Output.ColorSet {
				colorEnabled = colorEnabled && configuration.Output.Color
			}
		}
		if !dumbTerminal && !noColor {
			if configuration != nil && configuration.Output.EmojiSet {
				emojiEnabled = terminalOutput && configuration.Output.Emoji
			}
		}
		return display.NewOutputFilter(destination, !colorEnabled, !emojiEnabled)
	}
	return destination
}

func consolePrintln(values ...any) (int, error) {
	n, err := fmt.Fprintln(consoleWriter(os.Stdout), values...)
	recordConsoleOutputError(err)
	return n, err
}

func consolePrintf(format string, values ...any) (int, error) {
	n, err := fmt.Fprintf(consoleWriter(os.Stdout), format, values...)
	recordConsoleOutputError(err)
	return n, err
}

func consoleFprint(destination io.Writer, values ...any) (int, error) {
	n, err := fmt.Fprint(consoleWriter(destination), values...)
	if file, ok := destination.(*os.File); ok && file == os.Stdout {
		recordConsoleOutputError(err)
	}
	return n, err
}

func consoleFprintln(destination io.Writer, values ...any) (int, error) {
	n, err := fmt.Fprintln(consoleWriter(destination), values...)
	if file, ok := destination.(*os.File); ok && file == os.Stdout {
		recordConsoleOutputError(err)
	}
	return n, err
}

func consoleFprintf(destination io.Writer, format string, values ...any) (int, error) {
	n, err := fmt.Fprintf(consoleWriter(destination), format, values...)
	if file, ok := destination.(*os.File); ok && file == os.Stdout {
		recordConsoleOutputError(err)
	}
	return n, err
}

func recordConsoleOutputError(err error) {
	if err == nil {
		return
	}
	consoleOutputErrorMu.Lock()
	defer consoleOutputErrorMu.Unlock()
	if consoleOutputError == nil {
		consoleOutputError = err
	}
}

func takeConsoleOutputError() error {
	consoleOutputErrorMu.Lock()
	defer consoleOutputErrorMu.Unlock()
	err := consoleOutputError
	consoleOutputError = nil
	return err
}

func clearConsoleOutputError() {
	consoleOutputErrorMu.Lock()
	consoleOutputError = nil
	consoleOutputErrorMu.Unlock()
}
