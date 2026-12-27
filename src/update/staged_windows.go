//go:build windows

package update

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func readVersionSelector(stageDir, selectorPath string) ([]byte, error) {
	dirInfo, err := os.Lstat(stageDir)
	if os.IsNotExist(err) {
		return nil, err
	}
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("update staging directory is not protected")
	}
	info, err := os.Lstat(selectorPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64 {
		return nil, errors.New("staged update version selector is not a small regular file")
	}
	if !sameWindowsOwner(stageDir, selectorPath) {
		return nil, errors.New("staged update version selector has unexpected ownership")
	}
	file, err := openStagedNoFollow(selectorPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Size() > 64 {
		return nil, errors.New("staged update version selector changed while opened")
	}
	return io.ReadAll(io.LimitReader(file, 65))
}

func validReadyMarker(updateDir, readyPath string) (bool, error) {
	dirInfo, err := os.Lstat(updateDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	marker, err := os.Lstat(readyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || !marker.Mode().IsRegular() || marker.Mode()&os.ModeSymlink != 0 || marker.Size() > 64 {
		return false, errors.New("update readiness marker is not a protected regular file")
	}
	if !sameWindowsOwner(updateDir, readyPath) {
		return false, errors.New("update readiness marker has unexpected ownership")
	}
	return true, nil
}

func readPendingRecord(currentPath string) ([]byte, error) {
	path := pendingPath(currentPath)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 4096 {
		return nil, errors.New("pending update record is not a protected regular file")
	}
	if !sameWindowsOwner(currentPath, path) {
		return nil, errors.New("pending update record has unexpected ownership")
	}
	file, err := openStagedNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() > 4096 {
		return nil, errors.New("pending update record changed while opened")
	}
	return io.ReadAll(io.LimitReader(file, 4097))
}

func chownAttemptMarker(path string, serviceUID int) error {
	sid, _, _, err := windows.LookupSID("", "NT SERVICE\\jokes")
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, sid, nil, nil, nil)
}

func readAttemptMarker(updateDir, name string) ([]byte, error) {
	path := filepath.Join(updateDir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 4096 {
		return nil, errors.New("update attempt marker is not protected")
	}
	if !sameWindowsOwner(updateDir, path) {
		return nil, errors.New("update attempt marker has unexpected ownership")
	}
	file, err := openStagedNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() > 4096 {
		return nil, errors.New("update attempt marker changed while opened")
	}
	return io.ReadAll(io.LimitReader(file, 4097))
}

func copyVerifiedStageToInstall(stageDir, sourcePath, currentPath string) (string, error) {
	info, err := os.Lstat(sourcePath)
	if err != nil {
		return "", fmt.Errorf("inspect staged update: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("staged update must be a regular file")
	}
	if !sameWindowsOwner(stageDir, sourcePath) {
		return "", errors.New("staged update has unexpected ownership")
	}
	input, err := openStagedNoFollow(sourcePath)
	if err != nil {
		return "", fmt.Errorf("open staged update without following links: %w", err)
	}
	defer input.Close()
	opened, err := input.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return "", errors.New("staged update changed while it was opened")
	}
	output, err := os.CreateTemp(filepath.Dir(currentPath), ".jokes-update-protected-*")
	if err != nil {
		return "", fmt.Errorf("create protected update copy: %w", err)
	}
	name := output.Name()
	keep := false
	defer func() {
		_ = output.Close()
		if !keep {
			_ = os.Remove(name)
		}
	}()
	if err := output.Chmod(0o700); err != nil {
		return "", err
	}
	if _, err := io.Copy(output, input); err != nil {
		return "", fmt.Errorf("copy staged update: %w", err)
	}
	if err := output.Sync(); err != nil {
		return "", err
	}
	if err := output.Close(); err != nil {
		return "", err
	}
	keep = true
	return name, nil
}

func sameWindowsOwner(left, right string) bool {
	leftDescriptor, err := windows.GetNamedSecurityInfo(left, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil || leftDescriptor == nil {
		return false
	}
	rightDescriptor, err := windows.GetNamedSecurityInfo(right, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil || rightDescriptor == nil {
		return false
	}
	leftSID, _, leftErr := leftDescriptor.Owner()
	rightSID, _, rightErr := rightDescriptor.Owner()
	return leftErr == nil && rightErr == nil && windows.EqualSid(leftSID, rightSID)
}
