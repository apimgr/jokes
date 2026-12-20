package display

import (
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

// NewPlainOutputWriter removes terminal control sequences and emoji decorations
// from output when TERM declares a dumb terminal.
func NewPlainOutputWriter(destination io.Writer) io.Writer {
	if destination == nil || strings.TrimSpace(os.Getenv("TERM")) != "dumb" {
		return destination
	}
	return NewOutputFilter(destination, true, true)
}

// NewOutputFilter strips ANSI color and emoji decorations independently.
func NewOutputFilter(destination io.Writer, stripANSI, stripEmoji bool) io.Writer {
	if destination == nil || (!stripANSI && !stripEmoji) {
		return destination
	}
	return outputFilter{destination: destination, stripANSI: stripANSI, stripEmoji: stripEmoji}
}

type outputFilter struct {
	destination io.Writer
	stripANSI   bool
	stripEmoji  bool
}

func (writer outputFilter) Write(data []byte) (int, error) {
	clean := filteredText(data, writer.stripANSI, writer.stripEmoji)
	written, err := writer.destination.Write(clean)
	if err != nil {
		return 0, err
	}
	if written != len(clean) {
		return 0, io.ErrShortWrite
	}
	return len(data), nil
}

func filteredText(data []byte, stripANSI, stripEmoji bool) []byte {
	var result strings.Builder
	result.Grow(len(data))
	ansiState := byte(0)
	for len(data) > 0 {
		value, size := utf8.DecodeRune(data)
		if value == utf8.RuneError && size == 1 {
			result.WriteByte(' ')
			data = data[1:]
			continue
		}
		data = data[size:]
		if ansiState == 1 {
			ansiState = 0
			if value == '[' {
				ansiState = 2
			}
			continue
		}
		if ansiState == 2 {
			if value >= 0x40 && value <= 0x7e {
				ansiState = 0
			}
			continue
		}
		if stripANSI && value == '\x1b' {
			ansiState = 1
			continue
		}
		if stripEmoji {
			if replacement, ok := dumbEmojiReplacement(value); ok {
				result.WriteString(replacement)
				continue
			}
			if isEmojiRune(value) || value == '\ufe0f' || value == '\u200d' {
				continue
			}
		}
		result.WriteRune(value)
	}
	return []byte(result.String())
}

func dumbEmojiReplacement(value rune) (string, bool) {
	switch value {
	case '✅':
		return "[OK]", true
	case '❌', '🚫':
		return "[ERROR]", true
	case '⚠':
		return "[WARN]", true
	case '🛑':
		return "[STOP]", true
	default:
		return "", false
	}
}

func isEmojiRune(value rune) bool {
	return value >= 0x1f000 && value <= 0x1faff ||
		value >= 0x2600 && value <= 0x27bf ||
		value >= 0x2b00 && value <= 0x2bff
}
