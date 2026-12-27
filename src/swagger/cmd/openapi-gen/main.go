package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/apimgr/jokes/src/common/apisnapshot"
	"github.com/apimgr/jokes/src/swagger"
)

func main() {
	output := flag.String("output", "openapi.json", "generated OpenAPI JSON output path")
	check := flag.Bool("check", false, "compare a temporary generated candidate with the committed snapshot")
	flag.Parse()
	content := append(swagger.GenerateJSON(), '\n')
	if *check {
		tempRoot, err := apisnapshot.TempRoot()
		if err != nil {
			fmt.Fprintf(os.Stderr, "resolve project temp root: %v\n", err)
			os.Exit(1)
		}
		if err := apisnapshot.Compare(tempRoot, "apimgr", "jokes", "openapi.json", "openapi.json", content); err != nil {
			fmt.Fprintf(os.Stderr, "check OpenAPI snapshot: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if err := os.WriteFile(*output, content, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write OpenAPI output: %v\n", err)
		os.Exit(1)
	}
}
