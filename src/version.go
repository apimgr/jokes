package main

import (
	"strconv"
	"time"
)

var (
	ProjectName  = "jokes"
	Version      = "dev"
	CommitID     = "N/A"
	BuildDate    = "N/A"
	BuildEpoch   = "0"
	OfficialSite = ""
)

func buildEpoch() int64 {
	epoch, err := strconv.ParseInt(BuildEpoch, 10, 64)
	if err != nil || epoch <= 0 {
		return 0
	}
	return epoch
}

func buildDateFromEpoch(epoch int64) string {
	if epoch <= 0 {
		return "N/A"
	}
	return time.Unix(epoch, 0).UTC().Format("2006-01-02T15:04:05Z")
}

func init() {
	BuildDate = buildDateFromEpoch(buildEpoch())
}
