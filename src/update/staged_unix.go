//go:build !windows

package update

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func readVersionSelector(stageDir, selectorPath string) (data []byte, returnErr error) {
	dirInfo, err := os.Lstat(stageDir)
	if os.IsNotExist(err) {
		return nil, err
	}
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || dirInfo.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("update staging directory is not a protected directory")
	}
	info, err := os.Lstat(selectorPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64 {
		return nil, errors.New("staged update version selector is not a small regular file")
	}
	dirStat, dirOK := dirInfo.Sys().(*syscall.Stat_t)
	fileStat, fileOK := info.Sys().(*syscall.Stat_t)
	if !dirOK || !fileOK || dirStat.Uid != fileStat.Uid || os.Geteuid() != 0 && int(fileStat.Uid) != os.Geteuid() {
		return nil, errors.New("staged update version selector has unexpected ownership")
	}
	file, err := openStagedNoFollow(selectorPath)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := file.Close(); returnErr == nil {
			returnErr = closeErr
		}
	}()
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
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || !marker.Mode().IsRegular() || marker.Mode()&os.ModeSymlink != 0 || marker.Mode().Perm() != 0o600 || marker.Size() > 64 {
		return false, errors.New("update readiness marker is not a protected regular file")
	}
	dirStat, dirOK := dirInfo.Sys().(*syscall.Stat_t)
	fileStat, fileOK := marker.Sys().(*syscall.Stat_t)
	if !dirOK || !fileOK || dirStat.Uid != fileStat.Uid {
		return false, errors.New("update readiness marker has unexpected ownership")
	}
	return true, nil
}

func readPendingRecord(currentPath string) (data []byte, returnErr error) {
	path := pendingPath(currentPath)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	currentInfo, err := os.Lstat(currentPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
		return nil, errors.New("pending update record is not a protected regular file")
	}
	recordOwner, recordOK := info.Sys().(*syscall.Stat_t)
	currentOwner, currentOK := currentInfo.Sys().(*syscall.Stat_t)
	if !recordOK || !currentOK || recordOwner.Uid != currentOwner.Uid {
		return nil, errors.New("pending update record has unexpected ownership")
	}
	file, err := openStagedNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := file.Close(); returnErr == nil {
			returnErr = closeErr
		}
	}()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() > 4096 {
		return nil, errors.New("pending update record changed while opened")
	}
	return io.ReadAll(io.LimitReader(file, 4097))
}

func chownAttemptMarker(path string, serviceUID int) error { return os.Chown(path, serviceUID, -1) }

func readAttemptMarker(updateDir, name string) (data []byte, returnErr error) {
	path := filepath.Join(updateDir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	dirInfo, err := os.Lstat(updateDir)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() > 4096 || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("update attempt marker is not protected")
	}
	fileOwner, fileOK := info.Sys().(*syscall.Stat_t)
	dirOwner, dirOK := dirInfo.Sys().(*syscall.Stat_t)
	if !fileOK || !dirOK || fileOwner.Uid != dirOwner.Uid {
		return nil, errors.New("update attempt marker has unexpected ownership")
	}
	file, err := openStagedNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := file.Close(); returnErr == nil {
			returnErr = closeErr
		}
	}()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() > 4096 {
		return nil, errors.New("update attempt marker changed while opened")
	}
	return io.ReadAll(io.LimitReader(file, 4097))
}

func copyVerifiedStageToInstall(stageDir, sourcePath, currentPath string) (protectedPath string, returnErr error) {
	info, err := os.Lstat(sourcePath)
	if err != nil {
		return "", fmt.Errorf("inspect staged update: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("staged update must be a regular file")
	}
	dirInfo, err := os.Lstat(stageDir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || dirInfo.Mode().Perm()&0o077 != 0 {
		return "", errors.New("update staging directory is not a protected directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	dirStat, dirOK := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || !dirOK || stat.Uid != dirStat.Uid || os.Geteuid() != 0 && int(stat.Uid) != os.Geteuid() {
		return "", errors.New("staged update is not owned by the expected service identity")
	}
	input, err := openStagedNoFollow(sourcePath)
	if err != nil {
		return "", fmt.Errorf("open staged update without following links: %w", err)
	}
	defer func() {
		if closeErr := input.Close(); returnErr == nil {
			returnErr = closeErr
		}
	}()
	opened, err := input.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return "", errors.New("staged update changed while it was opened")
	}
	installDir := filepath.Dir(currentPath)
	output, err := os.CreateTemp(installDir, ".jokes-update-protected-*")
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
