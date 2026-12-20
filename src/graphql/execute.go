package graphql

import (
	"context"
	"strings"
	"sync"

	models "github.com/apimgr/jokes/src/server/model"
	gql "github.com/graph-gophers/graphql-go"
)

// QueryResolver provides the root fields declared by the public GraphQL schema.
type QueryResolver struct{}

// Joke looks up one joke by its public UUID.
func (QueryResolver) Joke(args struct{ ID gql.ID }) *JokeFieldResolver {
	return resolveJoke(models.GetJokeByPublicID(string(args.ID)))
}

// RandomJoke returns a random joke matching the optional category filters.
func (QueryResolver) RandomJoke(args struct {
	Category *string
	Exclude  *string
	LimitTo  *string
},
) *JokeFieldResolver {
	jokes := filteredJokes(args.LimitTo, args.Exclude)
	if args.Category != nil && strings.TrimSpace(*args.Category) != "" {
		jokes = models.FilterJokesByCategories(jokes, []string{strings.TrimSpace(*args.Category)}, nil)
	}
	selected := models.RandomJokesFrom(jokes, 1)
	if len(selected) == 0 {
		return nil
	}
	return resolveJoke(&selected[0])
}

// RandomJokes returns a bounded set of random jokes matching optional filters.
func (QueryResolver) RandomJokes(args struct {
	Count   int32
	Exclude *string
	LimitTo *string
},
) []*JokeFieldResolver {
	count := int(args.Count)
	if count < 1 {
		count = 1
	}
	if count > 100 {
		count = 100
	}
	selected := models.RandomJokesFrom(filteredJokes(args.LimitTo, args.Exclude), count)
	return resolveJokes(selected)
}

// AllJokes returns all jokes matching the optional category filters.
func (QueryResolver) AllJokes(args struct {
	LimitTo *string
	Exclude *string
},
) []*JokeFieldResolver {
	return resolveJokes(filteredJokes(args.LimitTo, args.Exclude))
}

// Categories lists the categories present in the loaded corpus.
func (QueryResolver) Categories() []string { return models.GetCategories() }

// JokesByCategory returns every joke in the requested category.
func (QueryResolver) JokesByCategory(args struct{ Category string }) []*JokeFieldResolver {
	return resolveJokes(models.GetJokesByCategory(args.Category))
}

// Stats returns aggregate joke and category counts.
func (QueryResolver) Stats() *StatsFieldResolver { return &StatsFieldResolver{} }

func filteredJokes(limitTo, exclude *string) []models.Joke {
	jokes := models.GetAllJokes()
	if limitTo != nil && strings.TrimSpace(*limitTo) != "" {
		jokes = models.FilterJokesByCategories(jokes, parseCategoryList(*limitTo), nil)
	}
	if exclude != nil && strings.TrimSpace(*exclude) != "" {
		jokes = models.FilterJokesByCategories(jokes, nil, splitCategories(*exclude))
	}
	return jokes
}

func resolveJoke(joke *models.Joke) *JokeFieldResolver {
	if joke == nil {
		return nil
	}
	return &JokeFieldResolver{joke: joke}
}

func resolveJokes(jokes []models.Joke) []*JokeFieldResolver {
	result := make([]*JokeFieldResolver, 0, len(jokes))
	for index := range jokes {
		result = append(result, resolveJoke(&jokes[index]))
	}
	return result
}

// JokeFieldResolver exposes the public joke fields to the GraphQL executor.
type JokeFieldResolver struct{ joke *models.Joke }

// ID returns the public UUID, never the internal corpus identifier.
func (r *JokeFieldResolver) ID() gql.ID { return gql.ID(r.joke.PublicID) }

// Type returns the joke format.
func (r *JokeFieldResolver) Type() string { return r.joke.Type }

// Joke returns the single-line joke text when the record has one.
func (r *JokeFieldResolver) Joke() *string {
	if r.joke.Joke == "" {
		return nil
	}
	return &r.joke.Joke
}

// Setup returns the setup text when the record is a two-part joke.
func (r *JokeFieldResolver) Setup() *string {
	if r.joke.Setup == "" {
		return nil
	}
	return &r.joke.Setup
}

// Delivery returns the punchline when the record is a two-part joke.
func (r *JokeFieldResolver) Delivery() *string {
	if r.joke.Delivery == "" {
		return nil
	}
	return &r.joke.Delivery
}

// Categories returns the joke's category names.
func (r *JokeFieldResolver) Categories() []string { return r.joke.Categories }

// StatsFieldResolver exposes aggregate corpus counts.
type StatsFieldResolver struct{}

// Total returns the number of loaded jokes.
func (StatsFieldResolver) Total() int32 { return int32(models.GetJokesCount()) }

// Categories returns one count for each loaded category.
func (StatsFieldResolver) Categories() []*CategoryStatsFieldResolver {
	categories := models.GetCategories()
	result := make([]*CategoryStatsFieldResolver, 0, len(categories))
	for _, name := range categories {
		result = append(result, &CategoryStatsFieldResolver{NameValue: name, CountValue: len(models.GetJokesByCategory(name))})
	}
	return result
}

// CategoryStatsFieldResolver exposes the aggregate count for one category.
type CategoryStatsFieldResolver struct {
	NameValue  string
	CountValue int
}

// Name returns the category name.
func (r CategoryStatsFieldResolver) Name() string { return r.NameValue }

// Count returns the number of jokes in the category.
func (r CategoryStatsFieldResolver) Count() int32 { return int32(r.CountValue) }

var (
	schemaOnce      sync.Once
	parsedSchema    *gql.Schema
	parsedSchemaErr error
)

// ParseSchema builds a validated GraphQL schema with bounded query complexity.
func ParseSchema() (*gql.Schema, error) {
	schemaOnce.Do(func() {
		parsedSchema, parsedSchemaErr = gql.ParseSchema(Schema, &QueryResolver{}, gql.MaxQueryLength(64*1024), gql.MaxDepth(20))
	})
	return parsedSchema, parsedSchemaErr
}

// Execute runs a GraphQL operation with standard parsing, validation and introspection.
func Execute(ctx context.Context, schema *gql.Schema, query, operationName string, variables map[string]interface{}) *gql.Response {
	return schema.Exec(ctx, query, operationName, variables)
}
