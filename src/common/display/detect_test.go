package display

import "testing"

func TestDetectDisplayEnvRecognizesSSHConnection(t *testing.T) {
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "192.0.2.10 54321 192.0.2.20 22")
	environment := DetectDisplayEnv()
	if !environment.IsSSH {
		t.Fatal("SSH_CONNECTION did not mark the session as remote")
	}
}

func TestDetectDisplayEnvRecognizesMoshEnvironment(t *testing.T) {
	for _, name := range []string{"MOSH", "MOSH_IP", "MOSH_KEY"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SSH_CLIENT", "")
			t.Setenv("SSH_TTY", "")
			t.Setenv("SSH_CONNECTION", "")
			t.Setenv("MOSH", "")
			t.Setenv("MOSH_IP", "")
			t.Setenv("MOSH_KEY", "")
			t.Setenv("TERM", "xterm-256color")
			t.Setenv(name, "1")
			if environment := DetectDisplayEnv(); !environment.IsMosh {
				t.Fatalf("%s did not mark the session as Mosh", name)
			}
		})
	}
}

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
		{name: "NO_COLOR does not disable terminal controls", env: DisplayEnv{IsTerminal: true}, noColor: "1", want: true},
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
	t.Setenv("NO_COLOR", "")
	env := DisplayEnv{IsTerminal: true, TerminalType: "dumb"}
	if !CanUseColor(env, true) {
		t.Fatal("explicit color override did not enable terminal color")
	}
	if CanUseANSI(env) {
		t.Fatal("TERM=dumb unexpectedly enabled general ANSI support")
	}
	t.Setenv("NO_COLOR", "1")
	if CanUseColor(env, true) {
		t.Fatal("explicit color override ignored NO_COLOR")
	}
}
