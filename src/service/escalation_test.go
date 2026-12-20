package service

import (
	"errors"
	"reflect"
	"testing"
)

func TestPrivilegeEscalationHooks(t *testing.T) {
	oldElevated := privilegeIsElevated
	oldCanEscalate := privilegeCanEscalate
	oldPromptMode := privilegePromptMode
	oldExec := privilegeExecElevated
	t.Cleanup(func() {
		privilegeIsElevated = oldElevated
		privilegeCanEscalate = oldCanEscalate
		privilegePromptMode = oldPromptMode
		privilegeExecElevated = oldExec
	})

	privilegeIsElevated = func() bool { return true }
	privilegeCanEscalate = func() bool { return true }
	privilegePromptMode = func() string { return "console" }
	if !IsElevated() || !CanEscalate() || ElevationPromptMode() != "console" {
		t.Fatal("privilege detection wrappers did not return their injected results")
	}

	if err := ExecElevated(nil, ""); err == nil {
		t.Fatal("ExecElevated accepted an empty argument list")
	}
	wantArgs := []string{"jokes", "--service=stop"}
	var gotArgs []string
	var gotUser string
	expectedErr := errors.New("runner failure")
	privilegeExecElevated = func(args []string, user string) error {
		gotArgs = append([]string(nil), args...)
		gotUser = user
		return expectedErr
	}
	if err := ExecElevated(wantArgs, "operator-selected"); !errors.Is(err, expectedErr) {
		t.Fatalf("ExecElevated error = %v, want wrapped runner error", err)
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) || gotUser != "operator-selected" {
		t.Fatalf("ExecElevated args/user = %v/%q, want %v/%q", gotArgs, gotUser, wantArgs, "operator-selected")
	}
}
