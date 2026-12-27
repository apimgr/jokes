package graphql

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/apimgr/jokes/src/common/textformat"
	models "github.com/apimgr/jokes/src/server/model"
)

func (QueryResolver) JokesRandomText(ctx context.Context, args struct {
	Category  *string
	LimitTo   *string
	Exclude   *string
	FirstName *string
	LastName  *string
}) (*string, error) {
	joke, err := (QueryResolver{}).JokesRandom(ctx, args)
	if err != nil {
		return nil, err
	}
	return formatJokeText(joke.joke, "/api/{api_version}/jokes/random.txt", "joke")
}

func (QueryResolver) JokesAllText(ctx context.Context, args struct {
	Page      *int32
	Limit     *int32
	Q         *string
	Category  *string
	LimitTo   *string
	Exclude   *string
	FirstName *string
	LastName  *string
}) (*string, error) {
	list, err := (QueryResolver{}).JokesAll(ctx, args)
	if err != nil {
		return nil, err
	}
	data := map[string]any{
		"jokes": jokeModels(list.JokesValue),
		"meta":  paginationMetaMap(list.MetaValue),
	}
	meta := data["meta"].(map[string]any)
	meta["limited_to_categories"] = optionalSlice(list.MetaValue.LimitedToCategoriesValue)
	meta["excluded_categories"] = optionalSlice(list.MetaValue.ExcludedCategoriesValue)
	return formatJokeText(data, "/api/{api_version}/jokes/all.txt", "")
}

func (QueryResolver) JokesSearchText(ctx context.Context, args struct {
	Q        string
	Category *string
	Page     *int32
	Limit    *int32
}) (*string, error) {
	list, err := (QueryResolver{}).JokesSearch(ctx, args)
	if err != nil {
		return nil, err
	}
	data := map[string]any{
		"jokes": jokeModels(list.JokesValue),
		"meta":  paginationMetaMap(list.MetaValue),
	}
	return formatJokeText(data, "/api/{api_version}/jokes/search.txt", "")
}

func (QueryResolver) JokesCategoriesText(ctx context.Context) (*string, error) {
	categories := (QueryResolver{}).JokesCategories(ctx)
	data := make([]map[string]any, 0, len(categories))
	for _, category := range categories {
		data = append(data, map[string]any{"category": category.CategoryValue, "count": category.CountValue})
	}
	return formatJokeText(data, "/api/{api_version}/jokes/categories.txt", "")
}

func (QueryResolver) JokesCountText(ctx context.Context) (*string, error) {
	counts := (QueryResolver{}).JokesCount(ctx)
	categories := make([]map[string]any, 0, len(counts.CategoriesValue))
	for _, category := range counts.CategoriesValue {
		categories = append(categories, map[string]any{"name": category.NameValue, "count": category.CountValue})
	}
	data := map[string]any{"total": counts.TotalValue, "categories": categories}
	return formatJokeText(data, "/api/{api_version}/jokes/count.txt", "")
}

func formatJokeText(value any, path, primary string) (*string, error) {
	body, err := json.Marshal(struct {
		OK   bool `json:"ok"`
		Data any  `json:"data"`
	}{OK: true, Data: value})
	if err != nil {
		return nil, graphQLError("INTERNAL_ERROR", http.StatusInternalServerError, "Joke text is unavailable")
	}
	text := textformat.Serialize(body, path, primary, "Retrieved successfully")
	return &text, nil
}

func jokeModels(resolvers []*JokeFieldResolver) []models.Joke {
	jokes := make([]models.Joke, 0, len(resolvers))
	for _, resolver := range resolvers {
		if resolver != nil && resolver.joke != nil {
			jokes = append(jokes, *resolver.joke)
		}
	}
	return jokes
}

func paginationMetaMap(meta PaginationMetaFieldResolver) map[string]any {
	result := make(map[string]any)
	if meta.TotalInDatabaseValue != nil {
		result["total_in_database"] = *meta.TotalInDatabaseValue
	}
	if meta.TotalMatchingValue != nil {
		result["total_matching"] = *meta.TotalMatchingValue
	}
	if meta.ReturnedValue != nil {
		result["returned"] = *meta.ReturnedValue
	}
	if meta.PageValue != nil {
		result["page"] = *meta.PageValue
	}
	if meta.LimitValue != nil {
		result["limit"] = *meta.LimitValue
	}
	if meta.LimitedToCategoriesValue != nil {
		result["limited_to_categories"] = *meta.LimitedToCategoriesValue
	}
	if meta.ExcludedCategoriesValue != nil {
		result["excluded_categories"] = *meta.ExcludedCategoriesValue
	}
	if meta.QueryValue != nil {
		result["query"] = *meta.QueryValue
	}
	return result
}

func optionalSlice(value *[]string) []string {
	if value == nil {
		return nil
	}
	return *value
}
