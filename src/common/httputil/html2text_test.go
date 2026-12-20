package httputil

import (
	"strings"
	"testing"
)

func TestHTML2TextConverterPreservesPageStructureAndSkipsControls(t *testing.T) {
	output := HTML2TextConverter(`<html><head><title>Jokes</title></head><body><h1>Jokes</h1><p>A <strong>good</strong> joke.</p><ul><li><a href="/browse">Browse</a></li></ul><form><button>Submit</button></form><script>alert(1)</script></body></html>`, 80)
	for _, expected := range []string{"JOKES", "A *good* joke.", "• Browse [/browse]"} {
		if !strings.Contains(output, expected) {
			t.Errorf("HTML2TextConverter() missing %q in %q", expected, output)
		}
	}
	for _, excluded := range []string{"<html", "Submit", "alert(1)"} {
		if strings.Contains(output, excluded) {
			t.Errorf("HTML2TextConverter() contains excluded %q in %q", excluded, output)
		}
	}
}

func TestHTML2TextConverterWrapsLongParagraphs(t *testing.T) {
	output := HTML2TextConverter(`<p>one two three four five six seven eight nine ten</p>`, 15)
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if len([]rune(line)) > 15 {
			t.Errorf("paragraph line %q exceeds width 15", line)
		}
	}
}
