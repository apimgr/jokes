//go:build !windows

package geoip

import "os"

func replaceGeoIPDatabase(staged, target string) error {
	return os.Rename(staged, target)
}
