//go:build darwin || freebsd

package service

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestVerifyBackupWritableReportsPathAndIdentityContext(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-backup")
	err := VerifyBackupWritable(missing)
	if err == nil || !strings.Contains(err.Error(), "path="+missing) || !strings.Contains(err.Error(), "owner=unknown") || !strings.Contains(err.Error(), "mode=unknown") || !strings.Contains(err.Error(), "user=") {
		t.Fatalf("VerifyBackupWritable() error = %v, want path, owner, mode, and user details", err)
	}
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := VerifyBackupWritable(directory); err != nil {
		t.Fatalf("VerifyBackupWritable() on writable directory = %v", err)
	}
}

func TestDropPrivilegesWithUsesServiceIdentityInOrder(t *testing.T) {
	euid := 0
	var calls []string
	err := dropPrivilegesWith(
		"/service/data",
		func() int { return euid },
		func(name string) (*user.User, error) {
			calls = append(calls, "lookup:"+name)
			return &user.User{Uid: "250", Gid: "250"}, nil
		},
		func(groups []int) error {
			calls = append(calls, "groups")
			if !reflect.DeepEqual(groups, []int{250}) {
				t.Fatalf("groups = %v", groups)
			}
			return nil
		},
		func(gid int) error {
			calls = append(calls, "gid")
			if gid != 250 {
				t.Fatalf("gid = %d", gid)
			}
			return nil
		},
		func(uid int) error {
			calls = append(calls, "uid")
			euid = uid
			if uid != 250 {
				t.Fatalf("uid = %d", uid)
			}
			return nil
		},
		func(key, value string) error {
			calls = append(calls, "home")
			if key != "HOME" || value != "/service/data" {
				t.Fatalf("environment = %s=%s", key, value)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"lookup:jokes", "groups", "gid", "uid", "home"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("privilege transition calls = %v, want %v", calls, want)
	}
}

func TestDropPrivilegesWithFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name string
		uid  string
		gid  string
		fail string
	}{
		{name: "invalid identity", uid: "root", gid: "250", fail: "invalid service account identity"},
		{name: "groups failure", uid: "250", gid: "250", fail: "set service supplementary groups"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := dropPrivilegesWith("/data", func() int { return 0 }, func(string) (*user.User, error) {
				return &user.User{Uid: test.uid, Gid: test.gid}, nil
			}, func([]int) error {
				if test.name == "groups failure" {
					return errors.New("denied")
				}
				return nil
			}, func(int) error { return nil }, func(int) error { return nil }, func(string, string) error { return nil })
			if err == nil || !strings.Contains(err.Error(), test.fail) {
				t.Fatalf("dropPrivilegesWith() error = %v, want %q", err, test.fail)
			}
		})
	}
}
