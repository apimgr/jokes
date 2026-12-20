package main

import "github.com/apimgr/jokes/src/app"

func main() {
	app.Main(app.BuildInfo{
		ProjectName:  ProjectName,
		Version:      Version,
		CommitID:     CommitID,
		BuildDate:    BuildDate,
		BuildEpoch:   BuildEpoch,
		OfficialSite: OfficialSite,
	})
}
