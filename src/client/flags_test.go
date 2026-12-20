package main

import (
	"errors"
	"testing"
)

func TestTruthyFlagParsingAndClientErrorUnwrap(t *testing.T) {
	var flag truthyFlag
	if err := flag.Set("yes"); err != nil || !bool(flag) || flag.String() != "true" || !flag.IsBoolFlag() {
		t.Fatalf("truthy flag after yes = %t, %q, %v", flag, flag.String(), err)
	}
	if err := flag.Set("off"); err != nil || bool(flag) || flag.String() != "false" {
		t.Fatalf("truthy flag after off = %t, %q, %v", flag, flag.String(), err)
	}
	if err := flag.Set("sometimes"); err == nil {
		t.Fatal("truthy flag accepted an invalid value")
	}

	want := errors.New("underlying client error")
	err := clientError(77, want)
	if !errors.Is(err, want) || clientExitCode(err) != 77 {
		t.Fatalf("client error = %v, exit code %d", err, clientExitCode(err))
	}
}
