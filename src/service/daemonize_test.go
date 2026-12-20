package service

import (
	"reflect"
	"testing"
)

func TestFilterDaemonFlag(t *testing.T) {
	input := []string{"--config", "/tmp/config", "--daemon", "--daemon=true", "-daemon=false", "--port=8080"}
	want := []string{"--config", "/tmp/config", "--port=8080"}
	if got := filterDaemonFlag(input); !reflect.DeepEqual(got, want) {
		t.Fatalf("filterDaemonFlag() = %#v, want %#v", got, want)
	}
}

func TestDaemonChildEnvironmentReplacesExistingMarker(t *testing.T) {
	got := daemonChildEnvironment([]string{"PATH=/bin", "_DAEMON_CHILD=0", "HOME=/tmp"})
	want := []string{"PATH=/bin", "HOME=/tmp", "_DAEMON_CHILD=1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("daemonChildEnvironment() = %#v, want %#v", got, want)
	}
}

func TestIsManagedInvocation(t *testing.T) {
	getenv := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	for _, test := range []struct {
		name       string
		env        map[string]string
		parentPID  int
		parentName string
		want       bool
	}{
		{name: "systemd invocation", env: map[string]string{"INVOCATION_ID": "id"}, want: true},
		{name: "openrc invocation", env: map[string]string{"RC_SVCNAME": "jokes"}, want: true},
		{name: "init parent", parentPID: 1, want: true},
		{name: "systemd parent", parentPID: 42, parentName: "systemd", want: true},
		{name: "manual shell", parentPID: 42, parentName: "bash", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := isManagedInvocation(getenv(test.env), test.parentPID, test.parentName); got != test.want {
				t.Fatalf("isManagedInvocation() = %t, want %t", got, test.want)
			}
		})
	}
}
