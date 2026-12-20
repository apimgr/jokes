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
		colorEnabled := terminalOutput && !dumbTerminal
		emojiEnabled := terminalOutput && !dumbTerminal
		configuration := currentConfig()
		switch colorFlag {
		case "yes":
			colorEnabled = terminalOutput
		case "no":
			colorEnabled = false
		default:
			if configuration != nil && configuration.Output.ColorSet {
				colorEnabled = colorEnabled && configuration.Output.Color
			} else if os.Getenv("NO_COLOR") != "" {
				colorEnabled = false
			}
		}
		if !dumbTerminal {
			if configuration != nil && configuration.Output.EmojiSet {
				emojiEnabled = terminalOutput && configuration.Output.Emoji
			} else if os.Getenv("NO_COLOR") != "" {
				emojiEnabled = false
			}
		}
		return display.NewOutputFilter(destination, !colorEnabled, !emojiEnabled)
	}
	return destination
}

func consolePrintln(values ...any) (int, error) {
	return fmt.Fprintln(consoleWriter(os.Stdout), values...)
}

func consolePrintf(format string, values ...any) (int, error) {
	return fmt.Fprintf(consoleWriter(os.Stdout), format, values...)
}

func consoleFprint(destination io.Writer, values ...any) (int, error) {
	return fmt.Fprint(consoleWriter(destination), values...)
}

func consoleFprintln(destination io.Writer, values ...any) (int, error) {
	return fmt.Fprintln(consoleWriter(destination), values...)
}

func consoleFprintf(destination io.Writer, format string, values ...any) (int, error) {
	return fmt.Fprintf(consoleWriter(destination), format, values...)
}
