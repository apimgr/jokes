package service

import (
	"errors"
	"os/user"
	"reflect"
	"strconv"
	"testing"
)

func TestPlatformServiceAccountCreationCommands(t *testing.T) {
	oldCommand := serviceAccountCommandRun
	oldLookPath := serviceAccountLookPath
	t.Cleanup(func() { serviceAccountCommandRun = oldCommand; serviceAccountLookPath = oldLookPath })
	serviceAccountLookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	var commands [][]string
	serviceAccountCommandRun = func(name string, args ...string) ([]byte, error) {
		commands = append(commands, append([]string{name}, args...))
		return nil, nil
	}
	if err := createMacOSServiceAccount(appName, 399, "/Library/Application Support/apimgr/jokes/data"); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 11 || commands[0][0] != "dscl" || !reflect.DeepEqual(commands[0][1:], []string{".", "-create", "/Groups/" + appName}) {
		t.Fatalf("macOS account commands = %v", commands)
	}
	if !reflect.DeepEqual(commands[8][1:], []string{".", "-create", "/Users/" + appName, "NFSHomeDirectory", "/Library/Application Support/apimgr/jokes/data"}) {
		t.Fatalf("macOS home command = %v", commands[8])
	}
	commands = nil
	if err := createFreeBSDServiceAccount(appName, 899, "/var/db/apimgr/jokes"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"pw", "groupadd", "-n", appName, "-g", "899"},
		{"pw", "useradd", "-n", appName, "-u", "899", "-g", "899", "-d", "/var/db/apimgr/jokes", "-s", "/usr/sbin/nologin", "-c", appName + " service account"},
	}
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("FreeBSD account commands = %v, want %v", commands, want)
	}
}

func TestPlatformServiceAccountRangesAndCreationDispatch(t *testing.T) {
	old := struct {
		root        string
		current     func() (*user.User, error)
		lookupUser  func(string) (*user.User, error)
		lookupGroup func(string) (*user.Group, error)
		lookupID    func(string) (*user.User, error)
		lookupGID   func(string) (*user.Group, error)
		lookPath    func(string) (string, error)
		command     func(string, ...string) ([]byte, error)
		home        string
	}{serviceRoot, serviceCurrentUser, serviceLookupUser, serviceLookupGroup, serviceLookupID, serviceLookupGroupID, serviceAccountLookPath, serviceAccountCommandRun, serviceAccountHome}
	t.Cleanup(func() {
		serviceRoot, serviceCurrentUser, serviceLookupUser, serviceLookupGroup = old.root, old.current, old.lookupUser, old.lookupGroup
		serviceLookupID, serviceLookupGroupID, serviceAccountCommandRun = old.lookupID, old.lookupGID, old.command
		serviceAccountLookPath = old.lookPath
		serviceAccountHome = old.home
	})
	serviceRoot = "/"
	serviceCurrentUser = func() (*user.User, error) { return &user.User{Uid: "0"}, nil }
	serviceLookupUser = func(name string) (*user.User, error) { return nil, user.UnknownUserError(name) }
	serviceLookupGroup = func(string) (*user.Group, error) { return nil, user.UnknownGroupError(appName) }
	serviceLookupID = func(value string) (*user.User, error) {
		id, _ := strconv.Atoi(value)
		return nil, user.UnknownUserIdError(id)
	}
	serviceLookupGroupID = func(value string) (*user.Group, error) { return nil, user.UnknownGroupIdError(value) }
	serviceAccountLookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	var commands [][]string
	serviceAccountCommandRun = func(name string, args ...string) ([]byte, error) {
		commands = append(commands, append([]string{name}, args...))
		return nil, nil
	}
	serviceAccountHome = "/var/lib/apimgr/jokes"
	if err := ensureServiceAccountFor("darwin"); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 11 || commands[0][0] != "dscl" || commands[1][len(commands[1])-1] != "399" {
		t.Fatalf("macOS creation did not select the top of 200-399: %v", commands)
	}
	commands = nil
	serviceAccountHome = "/var/lib/apimgr/jokes"
	if err := ensureServiceAccountFor("freebsd"); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 2 || !reflect.DeepEqual(commands[0], []string{"pw", "groupadd", "-n", appName, "-g", "899"}) {
		t.Fatalf("FreeBSD creation did not select the top of 200-899: %v", commands)
	}
	if _, err := availableServiceIDFor("unsupported"); err == nil {
		t.Fatal("unsupported platform returned a system ID")
	}
}

func TestReusableServiceAccountRequiresSystemIdentityAndNoLoginShell(t *testing.T) {
	for _, fixture := range []struct {
		account *user.User
		shell   string
	}{
		{account: &user.User{Uid: "0", Gid: "0"}, shell: "/usr/bin/false"},
		{account: &user.User{Uid: "1000", Gid: "1000"}, shell: "/usr/sbin/nologin"},
		{account: &user.User{Uid: "500", Gid: "500"}, shell: "/bin/sh"},
	} {
		if err := validateReusableServiceAccount(fixture.account, &user.Group{Gid: fixture.account.Gid}, fixture.shell); err == nil {
			t.Errorf("validateReusableServiceAccount(%+v) accepted an unsafe account", fixture.account)
		}
	}
	if err := validateReusableServiceAccount(&user.User{Uid: "500", Gid: "501"}, &user.Group{Gid: "501"}, "/usr/bin/false"); err != nil {
		t.Fatalf("existing safe system account with distinct UID/GID was rejected: %v", err)
	}
	if err := validateReusableServiceAccount(&user.User{Uid: "500", Gid: "501"}, &user.Group{Gid: "502"}, "/usr/bin/false"); err != nil {
		t.Fatalf("existing safe system account with a distinct named-group ID was rejected: %v", err)
	}
	if err := validateReusableServiceAccount(&user.User{Uid: "500", Gid: "501"}, &user.Group{Gid: "0"}, "/usr/bin/false"); err == nil {
		t.Fatal("existing system account with the root named group was accepted")
	}
}

func TestPlatformServiceAccountCommandErrorsAreReturned(t *testing.T) {
	oldCommand := serviceAccountCommandRun
	t.Cleanup(func() { serviceAccountCommandRun = oldCommand })
	serviceAccountCommandRun = func(string, ...string) ([]byte, error) { return []byte("denied"), errors.New("failed") }
	if err := createFreeBSDServiceAccount(appName, 899, "/var/db/apimgr/jokes"); err == nil {
		t.Fatal("FreeBSD user creation swallowed command failure")
	}
}
