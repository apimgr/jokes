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
