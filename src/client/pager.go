package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/term"
)

type clientOutput struct {
	buffer bytes.Buffer
	target io.Writer
	mode   string
}

func newClientOutput(target io.Writer, mode string) *clientOutput {
	return &clientOutput{target: target, mode: strings.ToLower(strings.TrimSpace(mode))}
}

func (output *clientOutput) Write(data []byte) (int, error) {
	return output.buffer.Write(data)
}

func (output *clientOutput) flush() error {
	if output.buffer.Len() == 0 {
		return nil
	}
	data := output.buffer.Bytes()
	usePager := output.mode == "always"
	if output.mode == "auto" {
		file, ok := output.target.(*os.File)
		if ok && term.IsTerminal(int(file.Fd())) {
			_, height, err := term.GetSize(int(file.Fd()))
			if err != nil {
				height = 24
			}
			usePager = bytes.Count(data, []byte{'\n'}) > height
		}
	}
	if !usePager {
		_, err := output.target.Write(data)
		return err
	}
	name, args := configuredPager()
	command := exec.Command(name, args...)
	command.Stdin = bytes.NewReader(data)
	command.Stdout = output.target
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		if _, writeErr := output.target.Write(data); writeErr != nil {
			return fmt.Errorf("run pager: %v; write output: %w", err, writeErr)
		}
	}
	return nil
}

func configuredPager() (string, []string) {
	if configured := strings.TrimSpace(os.Getenv("PAGER")); configured != "" {
		fields := strings.Fields(configured)
		if len(fields) > 0 {
			return fields[0], fields[1:]
		}
	}
	if _, err := exec.LookPath("less"); err == nil {
		return "less", []string{"-FRX"}
	}
	if _, err := exec.LookPath("more"); err == nil {
		return "more", nil
	}
	return "cat", nil
}
