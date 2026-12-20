//go:build !windows

package backup

import "golang.org/x/sys/unix"

// VolumeCapacity reports the filesystem size containing directory.
func VolumeCapacity(directory string) (int64, error) {
	var stats unix.Statfs_t
	if err := unix.Statfs(directory, &stats); err != nil {
		return 0, err
	}
	return int64(stats.Blocks) * int64(stats.Bsize), nil
}

// VolumeAvailable reports bytes available to the current user on the volume.
func VolumeAvailable(directory string) (int64, error) {
	var stats unix.Statfs_t
	if err := unix.Statfs(directory, &stats); err != nil {
		return 0, err
	}
	return int64(stats.Bavail) * int64(stats.Bsize), nil
}
