package graphql

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	projectserver "github.com/apimgr/jokes/src/server"
	models "github.com/apimgr/jokes/src/server/model"
	gql "github.com/graph-gophers/graphql-go"
	gqlerrors "github.com/graph-gophers/graphql-go/errors"
)

// QueryResolver implements the public, read-only fields derived from OpenAPI.
type QueryResolver struct{}

// Homepage returns localized public homepage data using the current request headers.
func (QueryResolver) Homepage(ctx context.Context) (*HomepageFieldResolver, error) {
	request, _ := ctx.Value(requestContextKey{}).(*http.Request)
	if request == nil {
		request = httptest.NewRequest(http.MethodGet, "http://jokes.example.test/api/v1/homepage", nil)
	}
	recorder := httptest.NewRecorder()
	projectserver.ContextHandler(projectserver.ServeHomepageJSON)(recorder, request)
	if recorder.Code != http.StatusOK {
		var failure struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(recorder.Body.Bytes(), &failure)
		code := failure.Error
		if code == "" {
			code = "INTERNAL_ERROR"
		}
		message := failure.Message
		if message == "" {
			message = "Homepage data is unavailable"
		}
		return nil, graphQLError(code, recorder.Code, message)
	}
	var envelope struct {
		Data projectserver.HomepageData `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		return nil, graphQLError("INTERNAL_ERROR", http.StatusInternalServerError, "Homepage data is unavailable")
	}
	return &HomepageFieldResolver{data: &envelope.Data}, nil
}

// HomepageFieldResolver exposes the normalized public homepage response.
type HomepageFieldResolver struct{ data *projectserver.HomepageData }

// Title returns the localized homepage title.
func (r *HomepageFieldResolver) Title() string { return r.data.Title }

// Description returns the localized homepage description.
func (r *HomepageFieldResolver) Description() string { return r.data.Description }

// Badge returns the optional homepage badge.
func (r *HomepageFieldResolver) Badge() *HomepageBadgeFieldResolver {
	if r.data.Badge == nil {
		return nil
	}
	return &HomepageBadgeFieldResolver{data: r.data.Badge}
}

// LeadComponent returns the optional primary component identifier.
func (r *HomepageFieldResolver) LeadComponent() *string { return r.data.LeadComponent }

// Actions returns the public homepage actions in declared order.
func (r *HomepageFieldResolver) Actions() []*HomepageActionFieldResolver {
	result := make([]*HomepageActionFieldResolver, 0, len(r.data.Actions))
	for index := range r.data.Actions {
		result = append(result, &HomepageActionFieldResolver{data: &r.data.Actions[index]})
	}
	return result
}

// Stats returns the localized collection statistics.
func (r *HomepageFieldResolver) Stats() []*HomepageStatFieldResolver {
	result := make([]*HomepageStatFieldResolver, 0, len(r.data.Stats))
	for index := range r.data.Stats {
		result = append(result, &HomepageStatFieldResolver{data: &r.data.Stats[index]})
	}
	return result
}

// Sections returns the declared homepage sections in order.
func (r *HomepageFieldResolver) Sections() []*HomepageSectionFieldResolver {
	result := make([]*HomepageSectionFieldResolver, 0, len(r.data.Sections))
	for index := range r.data.Sections {
		result = append(result, &HomepageSectionFieldResolver{data: &r.data.Sections[index]})
	}
	return result
}

// HomepageBadgeFieldResolver exposes a configured homepage badge.
type HomepageBadgeFieldResolver struct{ data *projectserver.HomepageBadge }

// Label returns the badge text.
func (r *HomepageBadgeFieldResolver) Label() string { return r.data.Label }

// Status returns the badge status.
func (r *HomepageBadgeFieldResolver) Status() string { return r.data.Status }

// HomepageActionFieldResolver exposes a public homepage action.
type HomepageActionFieldResolver struct{ data *projectserver.HomepageAction }

// ID returns the action identifier.
func (r *HomepageActionFieldResolver) ID() string { return r.data.ID }

// Label returns the localized action label.
func (r *HomepageActionFieldResolver) Label() string { return r.data.Label }

// URL returns the action's relative or absolute destination.
func (r *HomepageActionFieldResolver) URL() string { return r.data.URL }

// Primary reports whether the action is the primary call to action.
func (r *HomepageActionFieldResolver) Primary() bool { return r.data.Primary }

// HomepageStatFieldResolver exposes one localized homepage statistic.
type HomepageStatFieldResolver struct{ data *projectserver.HomepageStat }

// ID returns the statistic identifier.
func (r *HomepageStatFieldResolver) ID() string { return r.data.ID }

// Label returns the localized statistic label.
func (r *HomepageStatFieldResolver) Label() string { return r.data.Label }

// Value returns the localized statistic value.
func (r *HomepageStatFieldResolver) Value() string { return r.data.Value }

// HomepageSectionFieldResolver exposes a homepage section and its typed content.
type HomepageSectionFieldResolver struct {
	data *projectserver.HomepageSection
}

// ID returns the section identifier.
func (r *HomepageSectionFieldResolver) ID() string { return r.data.ID }

// Title returns the section title.
func (r *HomepageSectionFieldResolver) Title() string { return r.data.Title }

// Description returns the section description.
func (r *HomepageSectionFieldResolver) Description() string { return r.data.Description }

// Component returns the optional section component.
func (r *HomepageSectionFieldResolver) Component() *string {
	if r.data.Component == "" {
		return nil
	}
	return &r.data.Component
}

// Items returns the section's typed links.
func (r *HomepageSectionFieldResolver) Items() []*HomepageItemFieldResolver {
	result := make([]*HomepageItemFieldResolver, 0, len(r.data.Items))
	for index := range r.data.Items {
		result = append(result, &HomepageItemFieldResolver{data: &r.data.Items[index]})
	}
	return result
}

// Commands returns the section's typed commands.
func (r *HomepageSectionFieldResolver) Commands() []*HomepageCommandFieldResolver {
	result := make([]*HomepageCommandFieldResolver, 0, len(r.data.Commands))
	for index := range r.data.Commands {
		result = append(result, &HomepageCommandFieldResolver{data: &r.data.Commands[index]})
	}
	return result
}

// HomepageItemFieldResolver exposes one typed homepage section link.
type HomepageItemFieldResolver struct{ data *projectserver.HomepageItem }

// ID returns the item identifier.
func (r *HomepageItemFieldResolver) ID() string { return r.data.ID }

// Label returns the item label.
func (r *HomepageItemFieldResolver) Label() string { return r.data.Label }

// URL returns the optional item destination.
func (r *HomepageItemFieldResolver) URL() *string { return r.data.URL }

// Description returns the item description.
func (r *HomepageItemFieldResolver) Description() string { return r.data.Description }

// HomepageCommandFieldResolver exposes one typed homepage command.
type HomepageCommandFieldResolver struct {
	data *projectserver.HomepageCommand
}

// ID returns the command identifier.
func (r *HomepageCommandFieldResolver) ID() string { return r.data.ID }

// Lang returns the command language.
func (r *HomepageCommandFieldResolver) Lang() string { return r.data.Lang }

// Command returns the command text.
func (r *HomepageCommandFieldResolver) Command() string { return r.data.Command }

// JokesRandom returns one public joke after applying the REST filters.
func (QueryResolver) JokesRandom(ctx context.Context, args struct {
	Category  *string
	LimitTo   *string
	Exclude   *string
	FirstName *string
	LastName  *string
}) (*JokeFieldResolver, error) {
	jokes, err := randomCandidates(graphHTTPRequest(ctx, "/api/v1/jokes/random"), args.Category, args.LimitTo, args.Exclude)
	if err != nil {
		return nil, err
	}
	selected := models.RandomJokesFrom(jokes, 1)
	if len(selected) == 0 {
		return nil, graphQLError("NOT_FOUND", 404, "No jokes found matching the criteria")
	}
	firstName, lastName := optionalString(args.FirstName), optionalString(args.LastName)
	selected[0] = replaceJokeNames(selected[0], firstName, lastName)
	return resolveJoke(&selected[0]), nil
}

// JokesRandomCount returns a bounded set of public jokes after applying REST filters.
func (QueryResolver) JokesRandomCount(ctx context.Context, args struct {
	Count     int32
	Category  *string
	LimitTo   *string
	Exclude   *string
	FirstName *string
	LastName  *string
}) (*[]*JokeFieldResolver, error) {
	if args.Count < 1 || args.Count > 100 {
		return nil, graphQLError("BAD_REQUEST", 400, "Count must be a number between 1 and 100")
	}
	jokes, err := randomCandidates(graphHTTPRequest(ctx, "/api/v1/jokes/random"), args.Category, args.LimitTo, args.Exclude)
	if err != nil {
		return nil, err
	}
	selected := models.RandomJokesFrom(jokes, int(args.Count))
	if len(selected) == 0 {
		return nil, graphQLError("NOT_FOUND", 404, "No jokes found matching the criteria")
	}
	firstName, lastName := optionalString(args.FirstName), optionalString(args.LastName)
	for index := range selected {
		selected[index] = replaceJokeNames(selected[index], firstName, lastName)
	}
	result := resolveJokes(selected)
	return &result, nil
}

// JokesId returns a joke by its opaque public UUID.
func (QueryResolver) JokesId(ctx context.Context, args struct {
	ID        string
	FirstName *string
	LastName  *string
}) (*JokeFieldResolver, error) {
	request := graphHTTPRequest(ctx, "/api/v1/jokes/"+args.ID)
	if projectserver.GeoIPContentRestricted(request, "joke", args.ID) {
		return nil, graphQLError("NOT_FOUND", 404, "Joke not found")
	}
	joke := models.GetJokeByPublicID(args.ID)
	if joke == nil {
		return nil, graphQLError("NOT_FOUND", 404, "Joke not found")
	}
	updated := replaceJokeNames(*joke, optionalString(args.FirstName), optionalString(args.LastName))
	return resolveJoke(&updated), nil
}

// JokesAll returns a filtered and paginated joke collection.
func (QueryResolver) JokesAll(ctx context.Context, args struct {
	Page      *int32
	Limit     *int32
	Q         *string
	Category  *string
	LimitTo   *string
	Exclude   *string
	FirstName *string
	LastName  *string
}) (*JokeListFieldResolver, error) {
	page, limit, err := pageAndLimit(args.Page, args.Limit)
	if err != nil {
		return nil, err
	}
	query := strings.TrimSpace(optionalString(args.Q))
	if len(query) > 200 {
		return nil, graphQLError("BAD_REQUEST", 400, "q must be 200 characters or fewer")
	}
	request := graphHTTPRequest(ctx, "/api/v1/jokes/all")
	jokes := projectserver.FilterGeoIPRestrictedJokes(request, models.GetAllJokes())
	if category := strings.TrimSpace(optionalString(args.Category)); category != "" {
		if err := validateCategories([]string{category}); err != nil {
			return nil, err
		}
		jokes = models.FilterJokesByCategories(jokes, []string{category}, nil)
	}
	limitTo, err := checkedCategories(optionalString(args.LimitTo))
	if err != nil {
		return nil, err
	}
	excluded, err := checkedCategories(optionalString(args.Exclude))
	if err != nil {
		return nil, err
	}
	jokes = models.FilterJokesByCategories(jokes, limitTo, excluded)
	jokes = models.SearchJokes(jokes, query)
	total := len(jokes)
	jokes = models.Paginate(jokes, (page-1)*limit, limit)
	firstName, lastName := optionalString(args.FirstName), optionalString(args.LastName)
	if firstName != "" || lastName != "" {
		for index := range jokes {
			jokes[index] = replaceJokeNames(jokes[index], firstName, lastName)
		}
	}
	meta := PaginationMetaFieldResolver{
		TotalInDatabaseValue:     int32Value(int32(models.GetJokesCount())),
		TotalMatchingValue:       int32Value(int32(total)),
		ReturnedValue:            int32Value(int32(len(jokes))),
		PageValue:                int32Value(int32(page)),
		LimitValue:               int32Value(int32(limit)),
		LimitedToCategoriesValue: stringsValue(limitTo),
		ExcludedCategoriesValue:  stringsValue(excluded),
	}
	return &JokeListFieldResolver{JokesValue: resolveJokes(jokes), MetaValue: meta}, nil
}

// JokesSearch returns paginated text and category matches.
func (QueryResolver) JokesSearch(ctx context.Context, args struct {
	Q        string
	Category *string
	Page     *int32
	Limit    *int32
}) (*JokeListFieldResolver, error) {
	query := strings.TrimSpace(args.Q)
	if query == "" {
		return nil, graphQLError("BAD_REQUEST", 400, "q is required")
	}
	if len(query) > 200 {
		return nil, graphQLError("BAD_REQUEST", 400, "q must be 200 characters or fewer")
	}
	page, limit, err := pageAndLimit(args.Page, args.Limit)
	if err != nil {
		return nil, err
	}
	request := graphHTTPRequest(ctx, "/api/v1/jokes/search")
	jokes := projectserver.FilterGeoIPRestrictedJokes(request, models.GetAllJokes())
	if category := strings.TrimSpace(optionalString(args.Category)); category != "" {
		if err := validateCategories([]string{category}); err != nil {
			return nil, err
		}
		jokes = models.FilterJokesByCategories(jokes, []string{category}, nil)
	}
	jokes = models.SearchJokes(jokes, query)
	total := len(jokes)
	jokes = models.Paginate(jokes, (page-1)*limit, limit)
	return &JokeListFieldResolver{
		CategoryValue: stringValue(optionalString(args.Category)),
		JokesValue:    resolveJokes(jokes),
		MetaValue: PaginationMetaFieldResolver{
			QueryValue:         stringValue(query),
			TotalMatchingValue: int32Value(int32(total)),
			PageValue:          int32Value(int32(page)),
			LimitValue:         int32Value(int32(limit)),
		},
	}, nil
}

// JokesCategories returns the public category counts.
func (QueryResolver) JokesCategories(ctx context.Context) []*CategoryCountFieldResolver {
	categories := models.GetCategories()
	result := make([]*CategoryCountFieldResolver, 0, len(categories))
	for _, category := range categories {
		result = append(result, &CategoryCountFieldResolver{CategoryValue: category, CountValue: int32(len(models.GetJokesByCategory(category)))})
	}
	return result
}

// JokesCategoriesCategory returns a page of jokes in one category.
func (QueryResolver) JokesCategoriesCategory(ctx context.Context, args struct {
	Category string
	Page     *int32
	Limit    *int32
}) (*JokeListFieldResolver, error) {
	if err := validateCategories([]string{args.Category}); err != nil {
		return nil, err
	}
	page, limit, err := pageAndLimit(args.Page, args.Limit)
	if err != nil {
		return nil, err
	}
	request := graphHTTPRequest(ctx, "/api/v1/jokes/categories/"+args.Category)
	jokes := projectserver.FilterGeoIPRestrictedJokes(request, models.GetJokesByCategory(args.Category))
	total := len(jokes)
	jokes = models.Paginate(jokes, (page-1)*limit, limit)
	return &JokeListFieldResolver{
		CategoryValue: stringValue(args.Category),
		JokesValue:    resolveJokes(jokes),
		MetaValue: PaginationMetaFieldResolver{
			TotalMatchingValue: int32Value(int32(total)),
			PageValue:          int32Value(int32(page)),
			LimitValue:         int32Value(int32(limit)),
		},
	}, nil
}

// JokesCount returns the collection total and category counts.
func (QueryResolver) JokesCount(ctx context.Context) *CollectionCountsFieldResolver {
	categories := models.GetCategories()
	result := make([]*NamedCountFieldResolver, 0, len(categories))
	for _, category := range categories {
		result = append(result, &NamedCountFieldResolver{NameValue: category, CountValue: int32(len(models.GetJokesByCategory(category)))})
	}
	return &CollectionCountsFieldResolver{TotalValue: int32(models.GetJokesCount()), CategoriesValue: result}
}

func randomCandidates(request *http.Request, category, limitTo, exclude *string) ([]models.Joke, error) {
	jokes := projectserver.FilterGeoIPRestrictedJokes(request, models.GetAllJokes())
	if value := strings.TrimSpace(optionalString(category)); value != "" {
		if err := validateCategories([]string{value}); err != nil {
			return nil, err
		}
		jokes = models.FilterJokesByCategories(jokes, []string{value}, nil)
	}
	include, err := checkedCategories(optionalString(limitTo))
	if err != nil {
		return nil, err
	}
	excluded, err := checkedCategories(optionalString(exclude))
	if err != nil {
		return nil, err
	}
	return models.FilterJokesByCategories(jokes, include, excluded), nil
}

func checkedCategories(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	categories := parseCategoryList(value)
	if err := validateCategories(categories); err != nil {
		return nil, err
	}
	return categories, nil
}

func validateCategories(categories []string) error {
	invalid := make([]string, 0)
	for _, category := range categories {
		if !models.IsCategoryValid(category) {
			invalid = append(invalid, category)
		}
	}
	if len(invalid) == 0 {
		return nil
	}
	return graphQLError("BAD_REQUEST", 400, "Invalid categories: "+strings.Join(invalid, ", "))
}

func pageAndLimit(pageValue, limitValue *int32) (int, int, error) {
	page, limit := int32(1), int32(25)
	if pageValue != nil {
		page = *pageValue
	}
	if limitValue != nil {
		limit = *limitValue
	}
	if page < 1 || page > 1_000_000 || limit < 1 || limit > 100 {
		return 0, 0, graphQLError("BAD_REQUEST", 400, "page must be positive and limit must be between 1 and 100")
	}
	return int(page), int(limit), nil
}

func graphQLError(code string, status int, message string) error {
	queryError := gqlerrors.Errorf("%s", message)
	queryError.Extensions = map[string]any{"code": code, "status": status}
	return queryError
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func replaceJokeNames(joke models.Joke, firstName, lastName string) models.Joke {
	if firstName == "" && lastName == "" {
		return joke
	}
	joke.Joke = models.ReplaceNameInJoke(joke.Joke, firstName, lastName)
	joke.Setup = models.ReplaceNameInJoke(joke.Setup, firstName, lastName)
	joke.Delivery = models.ReplaceNameInJoke(joke.Delivery, firstName, lastName)
	return joke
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
func (r *JokeFieldResolver) ID() string { return r.joke.PublicID }

// Type returns the joke format.
func (r *JokeFieldResolver) Type() string { return r.joke.Type }

// Joke returns the single-line joke text when the record has one.
func (r *JokeFieldResolver) Joke() *string {
	if r.joke.Joke == "" {
		return nil
	}
	return &r.joke.Joke
}

// Setup returns the setup text when the record has one.
func (r *JokeFieldResolver) Setup() *string {
	if r.joke.Setup == "" {
		return nil
	}
	return &r.joke.Setup
}

// Delivery returns the punchline when the record has one.
func (r *JokeFieldResolver) Delivery() *string {
	if r.joke.Delivery == "" {
		return nil
	}
	return &r.joke.Delivery
}

// Categories returns the joke's category names.
func (r *JokeFieldResolver) Categories() []string { return r.joke.Categories }

// JokeListFieldResolver exposes a paginated joke response.
type JokeListFieldResolver struct {
	CategoryValue *string
	JokesValue    []*JokeFieldResolver
	MetaValue     PaginationMetaFieldResolver
}

// Category returns the category when a category-filtered list was requested.
func (r *JokeListFieldResolver) Category() *string { return r.CategoryValue }

// Jokes returns the page's joke items.
func (r *JokeListFieldResolver) Jokes() []*JokeFieldResolver { return r.JokesValue }

// Meta returns page metadata.
func (r *JokeListFieldResolver) Meta() PaginationMetaFieldResolver { return r.MetaValue }

// PaginationMetaFieldResolver exposes the optional metadata returned by list endpoints.
type PaginationMetaFieldResolver struct {
	TotalInDatabaseValue     *int32
	TotalMatchingValue       *int32
	ReturnedValue            *int32
	PageValue                *int32
	LimitValue               *int32
	LimitedToCategoriesValue *[]string
	ExcludedCategoriesValue  *[]string
	QueryValue               *string
}

// TotalInDatabase returns the corpus size when returned by the endpoint.
func (r PaginationMetaFieldResolver) TotalInDatabase() *int32 { return r.TotalInDatabaseValue }

// TotalMatching returns the matching record count when returned by the endpoint.
func (r PaginationMetaFieldResolver) TotalMatching() *int32 { return r.TotalMatchingValue }

// Returned returns the item count when returned by the endpoint.
func (r PaginationMetaFieldResolver) Returned() *int32 { return r.ReturnedValue }

// Page returns the page number when returned by the endpoint.
func (r PaginationMetaFieldResolver) Page() *int32 { return r.PageValue }

// Limit returns the page size when returned by the endpoint.
func (r PaginationMetaFieldResolver) Limit() *int32 { return r.LimitValue }

// LimitedToCategories returns the include filter when returned by the endpoint.
func (r PaginationMetaFieldResolver) LimitedToCategories() *[]string {
	return r.LimitedToCategoriesValue
}

// ExcludedCategories returns the exclusion filter when returned by the endpoint.
func (r PaginationMetaFieldResolver) ExcludedCategories() *[]string { return r.ExcludedCategoriesValue }

// Query returns the query string when returned by the endpoint.
func (r PaginationMetaFieldResolver) Query() *string { return r.QueryValue }

// CategoryCountFieldResolver exposes one category and its joke count.
type CategoryCountFieldResolver struct {
	CategoryValue string
	CountValue    int32
}

// Category returns the category name.
func (r CategoryCountFieldResolver) Category() string { return r.CategoryValue }

// Count returns the number of jokes in the category.
func (r CategoryCountFieldResolver) Count() int32 { return r.CountValue }

// CollectionCountsFieldResolver exposes the total and category statistics.
type CollectionCountsFieldResolver struct {
	TotalValue      int32
	CategoriesValue []*NamedCountFieldResolver
}

// Total returns the total number of jokes.
func (r CollectionCountsFieldResolver) Total() int32 { return r.TotalValue }

// Categories returns per-category counts.
func (r CollectionCountsFieldResolver) Categories() []*NamedCountFieldResolver {
	return r.CategoriesValue
}

// NamedCountFieldResolver exposes a count keyed by a stable category name.
type NamedCountFieldResolver struct {
	NameValue  string
	CountValue int32
}

// Name returns the category name.
func (r NamedCountFieldResolver) Name() string { return r.NameValue }

// Count returns the corresponding number of jokes.
func (r NamedCountFieldResolver) Count() int32 { return r.CountValue }

func int32Value(value int32) *int32 { return &value }

func stringsValue(value []string) *[]string {
	if value == nil {
		return nil
	}
	return &value
}

func stringValue(value string) *string { return &value }

type requestContextKey struct{}

// WithHTTPRequest attaches the current HTTP request to GraphQL execution.
func WithHTTPRequest(ctx context.Context, request *http.Request) context.Context {
	return context.WithValue(ctx, requestContextKey{}, request)
}

// ParseSchema builds the validated public GraphQL schema.
func ParseSchema() (*gql.Schema, error) {
	schemaOnce.Do(func() {
		parsedSchema, parsedSchemaErr = gql.ParseSchema(schemaSnapshot, &QueryResolver{}, gql.MaxQueryLength(64*1024), gql.MaxDepth(20))
	})
	return parsedSchema, parsedSchemaErr
}

// Execute runs a GraphQL operation using the shared schema.
func Execute(ctx context.Context, schema *gql.Schema, query, operationName string, variables map[string]interface{}) *gql.Response {
	if selectionComplexity(query) > maxSelectionComplexity {
		queryError := gqlerrors.Errorf("GraphQL query complexity exceeds the maximum of %d selections", maxSelectionComplexity)
		queryError.Extensions = map[string]any{"code": "QUERY_COMPLEXITY_EXCEEDED", "status": http.StatusBadRequest}
		return &gql.Response{Errors: []*gqlerrors.QueryError{queryError}}
	}
	response := schema.Exec(ctx, query, operationName, variables)
	for index := range response.Errors {
		if response.Errors[index].Extensions != nil {
			continue
		}
		if resolverError, ok := response.Errors[index].Err.(*gqlerrors.QueryError); ok {
			response.Errors[index].Extensions = resolverError.Extensions
		}
	}
	return response
}

var (
	schemaOnce      sync.Once
	parsedSchema    *gql.Schema
	parsedSchemaErr error
)
