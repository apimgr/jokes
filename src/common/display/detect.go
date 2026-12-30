package display

import (
	"os"
	"strings"

	"golang.org/x/term"
)

// DetectDisplayEnv detects terminal, remote-session, and native-display capabilities.
func DetectDisplayEnv() DisplayEnv {
	env := DisplayEnv{
		IsTerminal:   term.IsTerminal(int(os.Stdout.Fd())),
		TerminalType: strings.TrimSpace(os.Getenv("TERM")),
		IsSSH:        os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CONNECTION") != "",
		IsMosh:       os.Getenv("MOSH") != "" || os.Getenv("MOSH_IP") != "" || os.Getenv("MOSH_KEY") != "" || strings.Contains(strings.ToLower(os.Getenv("TERM")), "mosh"),
		IsScreen:     os.Getenv("STY") != "" || os.Getenv("TMUX") != "",
	}
	if env.IsTerminal {
		env.Cols, env.Rows, _ = term.GetSize(int(os.Stdout.Fd()))
	}
	env.detectPlatformDisplay()
	env.Mode = env.autoDetectDisplayMode()
	return env
}

// CanUseANSI reports whether cursor and styling escape sequences are supported.
func CanUseANSI(env DisplayEnv) bool {
	return env.IsTerminal && !env.IsDumbTerminal()
}

// CanUseColor reports whether color sequences may be emitted, including an explicit override.
func CanUseColor(env DisplayEnv, explicitYes bool) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if explicitYes {
		return env.IsTerminal
	}
	return CanUseANSI(env)
}
