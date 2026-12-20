package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/apimgr/jokes/src/swagger"
)

func main() {
	output := flag.String("output", "openapi.json", "generated OpenAPI JSON output path")
	flag.Parse()
	content := append(swagger.GenerateJSON(), '\n')
	if err := os.WriteFile(*output, content, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write OpenAPI output: %v\n", err)
		os.Exit(1)
	}
}
