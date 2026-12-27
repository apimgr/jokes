package server

import (
	models "github.com/apimgr/jokes/src/server/model"
)

// GraphQLAPIRootData returns the fixed public data exposed by GET /api/v1.
func GraphQLAPIRootData() GraphQLAPIRoot {
	base := APIBasePath()
	root := GraphQLAPIRoot{
		Message: "Welcome to the JOKES API",
		Version: AssetVersion,
		Stats:   GraphQLAPIRootStats{TotalJokes: int32(models.GetJokesCount()), Categories: int32(len(models.GetCategories()))},
		Endpoints: map[string]string{
			base + "/server/healthz":             "Health check endpoint",
			base + "/server/swagger":             "OpenAPI document",
			base + "/server/graphql":             "GraphQL endpoint",
			base + "/jokes/random":               "Get a random joke",
			base + "/jokes/random/:count":        "Get multiple random jokes (1-100)",
			base + "/jokes/:id":                  "Get a specific joke by ID",
			base + "/jokes/all":                  "Get all jokes with optional filtering",
			base + "/jokes/search":               "Search jokes",
			base + "/jokes/categories":           "Get all available categories",
			base + "/jokes/categories/:category": "Get jokes in a category",
			base + "/jokes/count":                "Get total number of jokes and category stats",
		},
	}
	return root
}

// GraphQLAPIRoot is the fixed public response shape of GET /api/v1.
type GraphQLAPIRoot struct {
	Message   string              `json:"message"`
	Version   string              `json:"version"`
	Stats     GraphQLAPIRootStats `json:"stats"`
	Endpoints map[string]string   `json:"endpoints"`
}

// GraphQLAPIRootStats contains the public catalog counts.
type GraphQLAPIRootStats struct {
	TotalJokes int32 `json:"total_jokes"`
	Categories int32 `json:"categories"`
}
