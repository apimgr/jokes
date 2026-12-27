//go:build windows

package update

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// CanInstallManually requires Windows ACL validation, which is performed by the app service controller.
func CanInstallManually(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	owner, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil || owner == nil {
		return false
	}
	parentPath := filepath.Dir(path)
	parentOwner, err := windows.GetNamedSecurityInfo(parentPath, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil || parentOwner == nil {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil {
		return false
	}
	fileSID, _, fileErr := owner.Owner()
	parentSID, _, parentErr := parentOwner.Owner()
	if fileErr != nil || parentErr != nil || !windows.EqualSid(fileSID, user.User.Sid) || !windows.EqualSid(parentSID, user.User.Sid) {
		return false
	}
	temporary, err := os.CreateTemp(parentPath, ".jokes-update-write-check-*")
	if err != nil {
		return false
	}
	temporaryPath := temporary.Name()
	if temporary.Close() != nil {
		_ = os.Remove(temporaryPath)
		return false
	}
	return os.Remove(temporaryPath) == nil
}
