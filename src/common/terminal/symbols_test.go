package terminal

import "testing"

func TestTerminalSymbolCatalogs(t *testing.T) {
	if TUISymbols.Success != "✓" || TUISymbols.Arrow != "→" || len(TUISymbols.Spinner) != 10 {
		t.Fatalf("Unicode terminal symbols do not match the catalog: %+v", TUISymbols)
	}
	if TUISymbolsASCII.Success != "[OK]" || TUISymbolsASCII.Arrow != "->" || len(TUISymbolsASCII.Spinner) != 4 {
		t.Fatalf("ASCII terminal symbols do not match the catalog: %+v", TUISymbolsASCII)
	}
}

func TestGetTUISymbolsRequiresUnicodeTerminalCapabilities(t *testing.T) {
	base := DisplayEnv{Enabled: true, StdoutTTY: true, Terminal: "xterm-256color", Locale: "en_US.UTF-8"}
	if symbols := GetTUISymbols(base); symbols.Success != TUISymbols.Success {
		t.Fatalf("UTF-8 terminal selected ASCII symbols: %+v", symbols)
	}
	for _, test := range []struct {
		name string
		env  DisplayEnv
	}{
		{name: "disabled", env: DisplayEnv{StdoutTTY: true, Terminal: "xterm", Locale: "en_US.UTF-8"}},
		{name: "not a tty", env: DisplayEnv{Enabled: true, Terminal: "xterm", Locale: "en_US.UTF-8"}},
		{name: "dumb terminal", env: DisplayEnv{Enabled: true, StdoutTTY: true, Terminal: "dumb", Locale: "en_US.UTF-8"}},
		{name: "missing locale", env: DisplayEnv{Enabled: true, StdoutTTY: true, Terminal: "xterm"}},
		{name: "non UTF-8 locale", env: DisplayEnv{Enabled: true, StdoutTTY: true, Terminal: "xterm", Locale: "C"}},
		{name: "windows code page", env: DisplayEnv{Enabled: true, StdoutTTY: true, Terminal: "xterm", Windows: true, OutputCode: 437}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if symbols := GetTUISymbols(test.env); symbols.Success != TUISymbolsASCII.Success {
				t.Fatalf("unsupported terminal selected Unicode symbols: %+v", symbols)
			}
		})
	}
	windowsUTF8 := DisplayEnv{Enabled: true, StdoutTTY: true, Terminal: "xterm", Windows: true, OutputCode: 65001}
	if symbols := GetTUISymbols(windowsUTF8); symbols.Success != TUISymbols.Success {
		t.Fatalf("UTF-8 Windows console selected ASCII symbols: %+v", symbols)
	}
}
