package display

import "testing"

func TestAutoDetectDisplayMode(t *testing.T) {
	tests := []struct {
		name string
		env  DisplayEnv
		want DisplayMode
	}{
		{name: "headless", want: DisplayModeHeadless},
		{name: "plain command output", env: DisplayEnv{IsTerminal: true, TerminalType: "dumb"}, want: DisplayModeCLI},
		{name: "remote terminal", env: DisplayEnv{IsTerminal: true, HasDisplay: true, IsSSH: true}, want: DisplayModeTUI},
		{name: "interactive terminal", env: DisplayEnv{IsTerminal: true}, want: DisplayModeTUI},
		{name: "native display", env: DisplayEnv{HasDisplay: true}, want: DisplayModeGUI},
		{name: "display without terminal", env: DisplayEnv{HasDisplay: true, IsMosh: true}, want: DisplayModeCLI},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.env.autoDetectDisplayMode(); got != test.want {
				t.Fatalf("autoDetectDisplayMode() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCanUseANSI(t *testing.T) {
	tests := []struct {
		name    string
		env     DisplayEnv
		noColor string
		want    bool
	}{
		{name: "terminal", env: DisplayEnv{IsTerminal: true}, want: true},
		{name: "dumb terminal", env: DisplayEnv{IsTerminal: true, TerminalType: "dumb"}},
		{name: "not terminal", env: DisplayEnv{}},
		{name: "NO_COLOR", env: DisplayEnv{IsTerminal: true}, noColor: "1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", test.noColor)
			if got := CanUseANSI(test.env); got != test.want {
				t.Fatalf("CanUseANSI() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestCanUseColorExplicitOverride(t *testing.T) {
	env := DisplayEnv{IsTerminal: true, TerminalType: "dumb"}
	if !CanUseColor(env, true) {
		t.Fatal("explicit color override did not enable terminal color")
	}
	if CanUseANSI(env) {
		t.Fatal("TERM=dumb unexpectedly enabled general ANSI support")
	}
}
