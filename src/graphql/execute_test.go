package graphql

import (
	"context"
	"strings"
	"testing"

	models "github.com/apimgr/jokes/src/server/model"
	gql "github.com/graph-gophers/graphql-go"
)

func TestExecutableSchemaParses(t *testing.T) {
	if _, err := ParseSchema(); err != nil {
		t.Fatalf("ParseSchema() error = %v", err)
	}
}

func TestQueryResolverAndFields(t *testing.T) {
	loadFixture(t)
	resolver := QueryResolver{}
	id := gql.ID("00000000-0000-4000-8000-000000000001")
	if got := resolver.Joke(struct{ ID gql.ID }{ID: id}); got == nil || got.ID() != id || got.Joke() == nil || *got.Joke() == "" {
		t.Fatalf("Joke() = %#v, want the matching public joke", got)
	}
	if resolver.Joke(struct{ ID gql.ID }{ID: gql.ID("missing")}) != nil {
		t.Fatal("Joke() returned a result for a missing public ID")
	}

	category := "dev"
	exclude := "explicit"
	limited := resolver.RandomJoke(struct {
		Category *string
		Exclude  *string
		LimitTo  *string
	}{Category: &category, Exclude: &exclude})
	if limited == nil || !strings.Contains(strings.Join(limited.Categories(), ","), "dev") {
		t.Fatalf("RandomJoke() with filters = %#v", limited)
	}
	emptyCategory := "missing-category"
	if got := resolver.RandomJoke(struct {
		Category *string
		Exclude  *string
		LimitTo  *string
	}{Category: &emptyCategory}); got != nil {
		t.Fatalf("RandomJoke() for an empty category = %#v, want nil", got)
	}
	if got := resolver.RandomJokes(struct {
		Count   int32
		Exclude *string
		LimitTo *string
	}{Count: 0}); len(got) != 1 {
		t.Fatalf("RandomJokes(count=0) returned %d items, want 1", len(got))
	}
	if got := resolver.RandomJokes(struct {
		Count   int32
		Exclude *string
		LimitTo *string
	}{Count: 101}); len(got) != 3 {
		t.Fatalf("RandomJokes(count=101) returned %d items, want all 3 fixture items", len(got))
	}
	if got := resolver.AllJokes(struct {
		LimitTo *string
		Exclude *string
	}{LimitTo: &category, Exclude: &exclude}); len(got) != 2 {
		t.Fatalf("AllJokes() returned %d items, want the two dev jokes", len(got))
	}
	if got := resolver.Categories(); len(got) != 3 {
		t.Fatalf("Categories() returned %v", got)
	}
	if got := resolver.JokesByCategory(struct{ Category string }{Category: "nerdy"}); len(got) != 1 {
		t.Fatalf("JokesByCategory() returned %d items, want 1", len(got))
	}

	stats := resolver.Stats()
	if stats.Total() != 3 || len(stats.Categories()) != 3 {
		t.Fatalf("Stats() total=%d categories=%d", stats.Total(), len(stats.Categories()))
	}
	for _, item := range stats.Categories() {
		if item.Name() == "" || item.Count() < 1 {
			t.Errorf("invalid category stats: name=%q count=%d", item.Name(), item.Count())
		}
	}

	fields := &JokeFieldResolver{joke: &models.Joke{
		PublicID: "00000000-0000-4000-8000-000000000004", Type: "twopart",
		Setup: "Why?", Delivery: "Because.", Categories: []string{"dev"},
	}}
	if fields.ID() == "" || fields.Type() != "twopart" || fields.Joke() != nil || fields.Setup() == nil || fields.Delivery() == nil || len(fields.Categories()) != 1 {
		t.Fatalf("two-part joke fields were not resolved: id=%q type=%q", fields.ID(), fields.Type())
	}
	fields.joke.Joke = "One line."
	fields.joke.Setup, fields.joke.Delivery = "", ""
	if fields.Joke() == nil || *fields.Joke() != "One line." || fields.Setup() != nil || fields.Delivery() != nil {
		t.Fatal("single-line joke fields were not resolved")
	}
	categoryStats := CategoryStatsFieldResolver{NameValue: "dev", CountValue: 2}
	if categoryStats.Name() != "dev" || categoryStats.Count() != 2 {
		t.Fatalf("category stats fields = %q, %d", categoryStats.Name(), categoryStats.Count())
	}
}

func TestExecuteUsesSchemaAndReturnsGraphQLResponse(t *testing.T) {
	loadFixture(t)
	schema, err := ParseSchema()
	if err != nil {
		t.Fatal(err)
	}
	response := Execute(context.Background(), schema, `{ stats { total } categories }`, "", nil)
	if len(response.Errors) != 0 || response.Data == nil || !strings.Contains(string(response.Data), `"total":3`) {
		t.Fatalf("Execute() response = %+v", response)
	}
}
