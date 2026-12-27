package graphql

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"

	"github.com/apimgr/jokes/src/common/i18n"
	projectserver "github.com/apimgr/jokes/src/server"
)

func (QueryResolver) Get() *APIRootFieldResolver {
	return &APIRootFieldResolver{data: projectserver.GraphQLAPIRootData()}
}

func (QueryResolver) ApiAutodiscover(ctx context.Context) (*AutodiscoverResolver, error) {
	request := graphHTTPRequest(ctx, "/api/autodiscover")
	recorder := httptest.NewRecorder()
	projectserver.ServeAutodiscover(recorder, request)
	var response struct {
		Data struct {
			Name    string `json:"name"`
			Version string `json:"version"`
			API     struct {
				CurrentVersion string `json:"current_version"`
			} `json:"api"`
			URLs          []string                            `json:"urls"`
			Onion         *string                             `json:"onion"`
			I2P           *string                             `json:"i2p"`
			CLIVersions   map[string]CLIBinaryVersionResolver `json:"cli_versions"`
			CLIMinVersion *string                             `json:"cli_min_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		return nil, graphQLError("INTERNAL_ERROR", http.StatusInternalServerError, "API discovery data is unavailable")
	}
	versions := make([]*AutodiscoverCLIVersionResolver, 0, len(response.Data.CLIVersions))
	for key, value := range response.Data.CLIVersions {
		item := value
		versions = append(versions, &AutodiscoverCLIVersionResolver{KeyValue: key, ValueValue: &item})
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].KeyValue < versions[j].KeyValue })
	return &AutodiscoverResolver{NameValue: response.Data.Name, VersionValue: response.Data.Version, APIVersionValue: response.Data.API.CurrentVersion, URLsValue: response.Data.URLs, OnionValue: response.Data.Onion, I2PValue: response.Data.I2P, CLIVersionsValue: versions, CLIMinVersionValue: response.Data.CLIMinVersion}, nil
}

type AutodiscoverResolver struct {
	NameValue, VersionValue, APIVersionValue string
	URLsValue                                []string
	OnionValue, I2PValue, CLIMinVersionValue *string
	CLIVersionsValue                         []*AutodiscoverCLIVersionResolver
}

func (r *AutodiscoverResolver) Name() string    { return r.NameValue }
func (r *AutodiscoverResolver) Version() string { return r.VersionValue }
func (r *AutodiscoverResolver) Api() *AutodiscoverAPIResolver {
	return &AutodiscoverAPIResolver{CurrentVersionValue: r.APIVersionValue}
}
func (r *AutodiscoverResolver) Urls() []string { return r.URLsValue }
func (r *AutodiscoverResolver) Onion() *string { return r.OnionValue }
func (r *AutodiscoverResolver) I2p() *string   { return r.I2PValue }
func (r *AutodiscoverResolver) CliVersions() []*AutodiscoverCLIVersionResolver {
	return r.CLIVersionsValue
}
func (r *AutodiscoverResolver) CliMinVersion() *string { return r.CLIMinVersionValue }

type AutodiscoverAPIResolver struct{ CurrentVersionValue string }

func (r *AutodiscoverAPIResolver) CurrentVersion() string { return r.CurrentVersionValue }

type AutodiscoverCLIVersionResolver struct {
	KeyValue   string
	ValueValue *CLIBinaryVersionResolver
}

func (r *AutodiscoverCLIVersionResolver) Key() string                      { return r.KeyValue }
func (r *AutodiscoverCLIVersionResolver) Value() *CLIBinaryVersionResolver { return r.ValueValue }

type CLIBinaryVersionResolver struct {
	VersionValue string `json:"version"`
	SHA256Value  string `json:"sha256"`
}

func (r *CLIBinaryVersionResolver) Version() string { return r.VersionValue }
func (r *CLIBinaryVersionResolver) Sha256() string  { return r.SHA256Value }

type APIRootFieldResolver struct{ data projectserver.GraphQLAPIRoot }

func (r *APIRootFieldResolver) Message() string { return r.data.Message }
func (r *APIRootFieldResolver) Version() string { return r.data.Version }
func (r *APIRootFieldResolver) Stats() *APIRootStatsResolver {
	return &APIRootStatsResolver{data: r.data.Stats}
}
func (r *APIRootFieldResolver) Endpoints() []*APIRootEndpointResolver {
	keys := make([]string, 0, len(r.data.Endpoints))
	for key := range r.data.Endpoints {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]*APIRootEndpointResolver, 0, len(keys))
	for _, key := range keys {
		result = append(result, &APIRootEndpointResolver{key: key, value: r.data.Endpoints[key]})
	}
	return result
}

type APIRootStatsResolver struct {
	data projectserver.GraphQLAPIRootStats
}

func (r *APIRootStatsResolver) TotalJokes() int32 { return r.data.TotalJokes }
func (r *APIRootStatsResolver) Categories() int32 { return r.data.Categories }

type APIRootEndpointResolver struct {
	key   string
	value string
}

func (r *APIRootEndpointResolver) Key() string   { return r.key }
func (r *APIRootEndpointResolver) Value() string { return r.value }

func (QueryResolver) ServerAbout(ctx context.Context) (*InfoData, error) {
	return serverInfo[InfoData](ctx, "about")
}

func (QueryResolver) ServerDpo(ctx context.Context) (*DPOData, error) {
	return serverInfo[DPOData](ctx, "dpo")
}

func (QueryResolver) ServerHelp(ctx context.Context) (*HelpData, error) {
	return serverInfo[HelpData](ctx, "help")
}

func (QueryResolver) ServerHelpMcp(ctx context.Context) (*MCPHelpData, error) {
	return serverInfo[MCPHelpData](ctx, "help/mcp")
}

func (QueryResolver) ServerPrivacy(ctx context.Context) (*PrivacyData, error) {
	return serverInfo[PrivacyData](ctx, "privacy")
}

func (QueryResolver) ServerSecurity(ctx context.Context) (*SecurityData, error) {
	return serverInfo[SecurityData](ctx, "security")
}

func (QueryResolver) ServerSecurityPolicy(ctx context.Context) (*SecurityPolicyData, error) {
	return serverInfo[SecurityPolicyData](ctx, "security/policy")
}

func (QueryResolver) ServerSecurityThanks(ctx context.Context) (*SecurityThanksData, error) {
	return serverInfo[SecurityThanksData](ctx, "security/thanks")
}

func (QueryResolver) ServerTerms(ctx context.Context) (*TermsData, error) {
	return serverInfo[TermsData](ctx, "terms")
}

func (QueryResolver) Health(ctx context.Context) (*HealthData, error) {
	request := graphHTTPRequest(ctx, "/api/v1/server/healthz")
	request.Header.Set("Accept", "application/json")
	recorder := httptest.NewRecorder()
	projectserver.ContextHandler(projectserver.ServeHealth)(recorder, request)
	var payload projectserver.HealthResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		return nil, graphQLError("INTERNAL_ERROR", http.StatusInternalServerError, "Health data is unavailable")
	}
	languageCookie, _ := request.Cookie("lang")
	cookieLanguage := ""
	if languageCookie != nil {
		cookieLanguage = languageCookie.Value
	}
	language := i18n.ResolveLanguage(request.URL.Query().Get("lang"), cookieLanguage, request.Header.Get("Accept-Language"))
	return &HealthData{payload: payload, language: language}, nil
}

func serverInfo[T any](ctx context.Context, page string) (*T, error) {
	request := graphHTTPRequest(ctx, "/api/v1/server/"+page)
	request.Header.Set("Accept", "application/json")
	recorder := httptest.NewRecorder()
	projectserver.ContextHandler(projectserver.ServeServerInfoJSON)(recorder, request)
	if recorder.Code != http.StatusOK {
		return nil, graphQLError("NOT_FOUND", recorder.Code, "Server information is unavailable")
	}
	var response struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		return nil, graphQLError("INTERNAL_ERROR", http.StatusInternalServerError, "Server information is unavailable")
	}
	return &response.Data, nil
}

func graphHTTPRequest(ctx context.Context, fallbackPath string) *http.Request {
	if current, ok := ctx.Value(requestContextKey{}).(*http.Request); ok && current != nil {
		cloned := current.Clone(ctx)
		if cloned.URL == nil {
			cloned.URL = httptest.NewRequest(http.MethodGet, "http://jokes.example.test"+fallbackPath, nil).URL
		}
		cloned.URL.Path = fallbackPath
		return cloned
	}
	return httptest.NewRequest(http.MethodGet, "http://jokes.example.test"+fallbackPath, nil).WithContext(ctx)
}

type InfoData struct {
	TitleValue   string `json:"title"`
	ContentValue string `json:"content"`
	FormatValue  string `json:"format"`
}

func (r *InfoData) Title() string   { return r.TitleValue }
func (r *InfoData) Content() string { return r.ContentValue }
func (r *InfoData) Format() string  { return r.FormatValue }

type DPOData struct {
	NameValue       string `json:"name"`
	EmailValue      string `json:"email"`
	PrivacyUrlValue string `json:"privacy_url"`
}

func (r *DPOData) Name() string       { return r.NameValue }
func (r *DPOData) Email() string      { return r.EmailValue }
func (r *DPOData) PrivacyUrl() string { return r.PrivacyUrlValue }

type HelpData struct {
	TitleValue   string          `json:"title"`
	ContentValue string          `json:"content"`
	FormatValue  string          `json:"format"`
	PagesValue   []*HelpPageData `json:"pages"`
}

func (r *HelpData) Title() string          { return r.TitleValue }
func (r *HelpData) Content() string        { return r.ContentValue }
func (r *HelpData) Format() string         { return r.FormatValue }
func (r *HelpData) Pages() []*HelpPageData { return r.PagesValue }

type HelpPageData struct {
	TitleValue string `json:"title"`
	PathValue  string `json:"path"`
}

func (r *HelpPageData) Title() string { return r.TitleValue }
func (r *HelpPageData) Path() string  { return r.PathValue }

type MCPHelpData struct {
	EnabledValue bool           `json:"enabled"`
	URLValue     string         `json:"url"`
	AliasesValue []string       `json:"aliases"`
	AuthValue    *MCPAuthData   `json:"auth"`
	ToolsValue   []*MCPToolData `json:"tools"`
	ProjectValue string         `json:"project"`
}

func (r *MCPHelpData) Enabled() bool         { return r.EnabledValue }
func (r *MCPHelpData) Url() string           { return r.URLValue }
func (r *MCPHelpData) Aliases() []string     { return r.AliasesValue }
func (r *MCPHelpData) Auth() *MCPAuthData    { return r.AuthValue }
func (r *MCPHelpData) Tools() []*MCPToolData { return r.ToolsValue }
func (r *MCPHelpData) Project() string       { return r.ProjectValue }

type MCPAuthData struct {
	SchemeValue string `json:"scheme"`
}

func (r *MCPAuthData) Scheme() string { return r.SchemeValue }

type MCPToolData struct {
	NameValue        string `json:"name"`
	DescriptionValue string `json:"description"`
}

func (r *MCPToolData) Name() string        { return r.NameValue }
func (r *MCPToolData) Description() string { return r.DescriptionValue }

type PrivacyData struct {
	SummaryValue    *PrivacySummaryData    `json:"summary"`
	CookiesValue    *PrivacyCookiesData    `json:"cookies"`
	DataValue       *PrivacyDataData       `json:"data"`
	TrackingValue   *PrivacyTrackingData   `json:"tracking"`
	RetentionValue  *PrivacyRetentionData  `json:"retention"`
	ThirdPartyValue *PrivacyThirdPartyData `json:"third_party"`
	CCPAValue       *PrivacyCCPAData       `json:"ccpa"`
	ContentValue    *PrivacyContentData    `json:"content"`
}

func (r *PrivacyData) Summary() *PrivacySummaryData       { return r.SummaryValue }
func (r *PrivacyData) Cookies() *PrivacyCookiesData       { return r.CookiesValue }
func (r *PrivacyData) Data() *PrivacyDataData             { return r.DataValue }
func (r *PrivacyData) Tracking() *PrivacyTrackingData     { return r.TrackingValue }
func (r *PrivacyData) Retention() *PrivacyRetentionData   { return r.RetentionValue }
func (r *PrivacyData) ThirdParty() *PrivacyThirdPartyData { return r.ThirdPartyValue }
func (r *PrivacyData) Ccpa() *PrivacyCCPAData             { return r.CCPAValue }
func (r *PrivacyData) Content() *PrivacyContentData       { return r.ContentValue }

type PrivacySummaryData struct {
	DataStoredOnServerValue bool `json:"data_stored_on_server"`
	DataSoldValue           bool `json:"data_sold"`
	UserControlValue        bool `json:"user_control"`
}

func (r *PrivacySummaryData) DataStoredOnServer() bool { return r.DataStoredOnServerValue }
func (r *PrivacySummaryData) DataSold() bool           { return r.DataSoldValue }
func (r *PrivacySummaryData) UserControl() bool        { return r.UserControlValue }

type PrivacyCookiesData struct {
	EssentialValue   *PrivacyCookieData `json:"essential"`
	PreferencesValue *PrivacyCookieData `json:"preferences"`
	AnalyticsValue   *PrivacyCookieData `json:"analytics"`
}

func (r *PrivacyCookiesData) Essential() *PrivacyCookieData   { return r.EssentialValue }
func (r *PrivacyCookiesData) Preferences() *PrivacyCookieData { return r.PreferencesValue }
func (r *PrivacyCookiesData) Analytics() *PrivacyCookieData   { return r.AnalyticsValue }

type PrivacyCookieData struct {
	EnabledValue     bool   `json:"enabled"`
	DescriptionValue string `json:"description"`
}

func (r *PrivacyCookieData) Enabled() bool       { return r.EnabledValue }
func (r *PrivacyCookieData) Description() string { return r.DescriptionValue }

type PrivacyDataData struct {
	SoldValue           bool                  `json:"sold"`
	StoredOnServerValue bool                  `json:"stored_on_server"`
	SharingValue        []*PrivacySharingData `json:"sharing"`
}

func (r *PrivacyDataData) Sold() bool                     { return r.SoldValue }
func (r *PrivacyDataData) StoredOnServer() bool           { return r.StoredOnServerValue }
func (r *PrivacyDataData) Sharing() []*PrivacySharingData { return r.SharingValue }

type PrivacySharingData struct {
	ConditionValue string `json:"condition"`
	WhenValue      string `json:"when"`
	DataValue      string `json:"data"`
}

func (r *PrivacySharingData) Condition() string { return r.ConditionValue }
func (r *PrivacySharingData) When() string      { return r.WhenValue }
func (r *PrivacySharingData) Data() string      { return r.DataValue }

type PrivacyTrackingData struct {
	EnabledValue  bool   `json:"enabled"`
	TypeValue     string `json:"type"`
	TypeNameValue string `json:"type_name"`
}

func (r *PrivacyTrackingData) Enabled() bool    { return r.EnabledValue }
func (r *PrivacyTrackingData) Type() string     { return r.TypeValue }
func (r *PrivacyTrackingData) TypeName() string { return r.TypeNameValue }

type PrivacyRetentionData struct {
	PeriodValue            string `json:"period"`
	ExportAvailableValue   bool   `json:"export_available"`
	DeletionAvailableValue bool   `json:"deletion_available"`
}

func (r *PrivacyRetentionData) Period() string          { return r.PeriodValue }
func (r *PrivacyRetentionData) ExportAvailable() bool   { return r.ExportAvailableValue }
func (r *PrivacyRetentionData) DeletionAvailable() bool { return r.DeletionAvailableValue }

type PrivacyThirdPartyData struct {
	ServicesValue []*PrivacyServiceData `json:"services"`
}

func (r *PrivacyThirdPartyData) Services() []*PrivacyServiceData { return r.ServicesValue }

type PrivacyServiceData struct {
	NameValue      string `json:"name"`
	PurposeValue   string `json:"purpose"`
	DataSentValue  string `json:"data_sent"`
	PolicyURLValue string `json:"policy_url"`
}

func (r *PrivacyServiceData) Name() string      { return r.NameValue }
func (r *PrivacyServiceData) Purpose() string   { return r.PurposeValue }
func (r *PrivacyServiceData) DataSent() string  { return r.DataSentValue }
func (r *PrivacyServiceData) PolicyUrl() string { return r.PolicyURLValue }

type PrivacyCCPAData struct {
	ApplicableValue   bool   `json:"applicable"`
	OptOutURLValue    string `json:"opt_out_url"`
	UserOptedOutValue bool   `json:"user_opted_out"`
}

func (r *PrivacyCCPAData) Applicable() bool   { return r.ApplicableValue }
func (r *PrivacyCCPAData) OptOutUrl() string  { return r.OptOutURLValue }
func (r *PrivacyCCPAData) UserOptedOut() bool { return r.UserOptedOutValue }

type PrivacyContentData struct {
	ConsentMessageValue string `json:"consent_message"`
	DataUsageValue      string `json:"data_usage"`
	OperatorValue       string `json:"operator"`
	FormatValue         string `json:"format"`
}

func (r *PrivacyContentData) ConsentMessage() string { return r.ConsentMessageValue }
func (r *PrivacyContentData) DataUsage() string      { return r.DataUsageValue }
func (r *PrivacyContentData) Operator() string       { return r.OperatorValue }
func (r *PrivacyContentData) Format() string         { return r.FormatValue }

type SecurityData struct {
	ContactsValue  []*SecurityContactData `json:"contacts"`
	ExpiresValue   string                 `json:"expires"`
	PGPValue       *SecurityPGPData       `json:"pgp"`
	PolicyURLValue string                 `json:"policy_url"`
	ThanksURLValue string                 `json:"thanks_url"`
	ReportURLValue *string                `json:"report_url"`
}

func (r *SecurityData) Contacts() []*SecurityContactData { return r.ContactsValue }
func (r *SecurityData) Expires() string                  { return r.ExpiresValue }
func (r *SecurityData) Pgp() *SecurityPGPData            { return r.PGPValue }
func (r *SecurityData) PolicyUrl() string                { return r.PolicyURLValue }
func (r *SecurityData) ThanksUrl() string                { return r.ThanksURLValue }
func (r *SecurityData) ReportUrl() *string               { return r.ReportURLValue }

type SecurityContactData struct {
	TypeValue  string `json:"type"`
	ValueValue string `json:"value"`
}

func (r *SecurityContactData) Type() string  { return r.TypeValue }
func (r *SecurityContactData) Value() string { return r.ValueValue }

type SecurityPGPData struct {
	AvailableValue   bool    `json:"available"`
	URLValue         *string `json:"url"`
	FingerprintValue *string `json:"fingerprint"`
}

func (r *SecurityPGPData) Available() bool      { return r.AvailableValue }
func (r *SecurityPGPData) Url() *string         { return r.URLValue }
func (r *SecurityPGPData) Fingerprint() *string { return r.FingerprintValue }

type SecurityPolicyData struct {
	PolicyValue string `json:"policy"`
}

func (r *SecurityPolicyData) Policy() string { return r.PolicyValue }

type SecurityThanksData struct {
	EntriesValue []*SecurityThanksEntryData `json:"entries"`
}

func (r *SecurityThanksData) Entries() []*SecurityThanksEntryData { return r.EntriesValue }

type SecurityThanksEntryData struct {
	CreditValue   string `json:"credit"`
	DateValue     string `json:"date"`
	SeverityValue string `json:"severity"`
}

func (r *SecurityThanksEntryData) Credit() string   { return r.CreditValue }
func (r *SecurityThanksEntryData) Date() string     { return r.DateValue }
func (r *SecurityThanksEntryData) Severity() string { return r.SeverityValue }

type TermsData struct {
	AcceptableUseValue string `json:"acceptable_use"`
	AcceptanceValue    string `json:"acceptance"`
	GoverningLawValue  string `json:"governing_law"`
	LiabilityValue     string `json:"liability"`
}

func (r *TermsData) AcceptableUse() string { return r.AcceptableUseValue }
func (r *TermsData) Acceptance() string    { return r.AcceptanceValue }
func (r *TermsData) GoverningLaw() string  { return r.GoverningLawValue }
func (r *TermsData) Liability() string     { return r.LiabilityValue }

type HealthData struct {
	payload  projectserver.HealthResponse
	language string
}

func (r *HealthData) Project() *HealthProjectData {
	return &HealthProjectData{payload: r.payload.Project}
}
func (r *HealthData) Status() string { return r.payload.Status }
func (r *HealthData) PendingRestart() *bool {
	if !r.payload.PendingRestart {
		return nil
	}
	pendingRestart := true
	return &pendingRestart
}
func (r *HealthData) DegradedReasons() *[]string {
	if len(r.payload.DegradedReasons) == 0 {
		return nil
	}
	return &r.payload.DegradedReasons
}
func (r *HealthData) RestartReason() *[]string {
	if r.payload.RestartReason == nil {
		return nil
	}
	return &r.payload.RestartReason
}
func (r *HealthData) Version() string         { return r.payload.Version }
func (r *HealthData) GoVersion() string       { return r.payload.GoVersion }
func (r *HealthData) Build() *HealthBuildData { return &HealthBuildData{payload: r.payload.Build} }
func (r *HealthData) Uptime() string          { return r.payload.Uptime }
func (r *HealthData) Mode() string            { return r.payload.Mode }
func (r *HealthData) DbType() string          { return r.payload.DBType }
func (r *HealthData) DbLocality() string      { return r.payload.DBLocality }
func (r *HealthData) Timestamp() string {
	return r.payload.Timestamp.Format("2006-01-02T15:04:05Z07:00")
}
func (r *HealthData) Features() *HealthFeaturesData {
	return &HealthFeaturesData{TorValue: r.payload.Features.Tor, I2PValue: r.payload.Features.I2P, GeoIPValue: r.payload.Features.GeoIP, CacheValue: r.payload.Features.Cache, DatabaseValue: r.payload.Features.Database, DatabasePresent: r.payload.DBLocality == "remote"}
}
func (r *HealthData) Maintenance() *HealthMaintenanceData {
	if r.payload.Maintenance == nil {
		return nil
	}
	return &HealthMaintenanceData{payload: r.payload.Maintenance}
}
func (r *HealthData) Checks() []*HealthCheckEntryData {
	var raw map[string]string
	b, _ := json.Marshal(r.payload.Checks)
	_ = json.Unmarshal(b, &raw)
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]*HealthCheckEntryData, 0, len(keys))
	for _, key := range keys {
		result = append(result, &HealthCheckEntryData{
			NameValue:    key,
			StatusValue:  raw[key],
			MessageValue: i18n.T(r.language, "health.check_status."+raw[key]),
		})
	}
	return result
}
func (r *HealthData) Stats() []*HealthStatEntryData {
	return []*HealthStatEntryData{
		{NameValue: "active_connections", ValueData: Int64(r.payload.Stats.ActiveConns)},
		{NameValue: "jokes_total", ValueData: Int64(r.payload.Stats.JokesTotal)},
		{NameValue: "requests_24h", ValueData: Int64(r.payload.Stats.Requests24h)},
		{NameValue: "requests_total", ValueData: Int64(r.payload.Stats.RequestsTotal)},
	}
}

type HealthCheckEntryData struct {
	NameValue    string
	StatusValue  string
	MessageValue string
}
type HealthStatEntryData struct {
	NameValue string
	ValueData Int64
}
type HealthFeaturesData struct {
	TorValue        projectserver.HealthOverlay
	I2PValue        projectserver.HealthI2P
	GeoIPValue      string
	CacheValue      projectserver.HealthCache
	DatabaseValue   *projectserver.HealthDatabase
	DatabasePresent bool
}

func (r *HealthCheckEntryData) Name() string          { return r.NameValue }
func (r *HealthCheckEntryData) Status() string        { return r.StatusValue }
func (r *HealthCheckEntryData) Message() string       { return r.MessageValue }
func (r *HealthStatEntryData) Name() string           { return r.NameValue }
func (r *HealthStatEntryData) Value() Int64           { return r.ValueData }
func (r *HealthFeaturesData) Tor() *HealthOverlayData { return &HealthOverlayData{payload: r.TorValue} }
func (r *HealthFeaturesData) I2p() *HealthI2PData     { return &HealthI2PData{payload: r.I2PValue} }
func (r *HealthFeaturesData) Geoip() string           { return r.GeoIPValue }
func (r *HealthFeaturesData) Cache() *HealthCacheData { return &HealthCacheData{payload: r.CacheValue} }
func (r *HealthFeaturesData) Database() *HealthDatabaseData {
	if !r.DatabasePresent || r.DatabaseValue == nil {
		return nil
	}
	return &HealthDatabaseData{payload: *r.DatabaseValue}
}

type HealthProjectData struct{ payload projectserver.HealthProject }

func (r *HealthProjectData) Name() string        { return r.payload.Name }
func (r *HealthProjectData) Tagline() string     { return r.payload.Tagline }
func (r *HealthProjectData) Description() string { return r.payload.Description }

type HealthBuildData struct{ payload projectserver.HealthBuild }

func (r *HealthBuildData) Commit() string { return r.payload.Commit }
func (r *HealthBuildData) Date() string   { return r.payload.Date }

type HealthCacheData struct{ payload projectserver.HealthCache }

func (r *HealthCacheData) Fallback() bool { return r.payload.Fallback }

type HealthDatabaseData struct{ payload projectserver.HealthDatabase }

func (r *HealthDatabaseData) Fallback() bool { return r.payload.Fallback }

type HealthOverlayData struct{ payload projectserver.HealthOverlay }

func (r *HealthOverlayData) Enabled() bool    { return r.payload.Enabled }
func (r *HealthOverlayData) Running() bool    { return r.payload.Running }
func (r *HealthOverlayData) State() string    { return r.payload.State }
func (r *HealthOverlayData) Status() string   { return r.payload.Status }
func (r *HealthOverlayData) Hostname() string { return r.payload.Hostname }

type HealthI2PData struct{ payload projectserver.HealthI2P }

func (r *HealthI2PData) Enabled() bool    { return r.payload.Enabled }
func (r *HealthI2PData) Running() bool    { return r.payload.Running }
func (r *HealthI2PData) State() string    { return r.payload.State }
func (r *HealthI2PData) Status() string   { return r.payload.Status }
func (r *HealthI2PData) Hostname() string { return r.payload.Hostname }
func (r *HealthI2PData) Provider() string { return r.payload.Provider }

type HealthMaintenanceData struct {
	payload *projectserver.MaintenanceInfo
}

func (r *HealthMaintenanceData) Reason() string  { return r.payload.Reason }
func (r *HealthMaintenanceData) Message() string { return r.payload.Message }
func (r *HealthMaintenanceData) Since() string   { return r.payload.Since }
func (r *HealthMaintenanceData) SelfHealing() *HealthSelfHealingData {
	return &HealthSelfHealingData{payload: r.payload.SelfHealing}
}

type HealthSelfHealingData struct{ payload projectserver.SelfHealingInfo }

func (r *HealthSelfHealingData) Enabled() bool        { return r.payload.Enabled }
func (r *HealthSelfHealingData) Exhausted() bool      { return r.payload.Exhausted }
func (r *HealthSelfHealingData) Attempts() int32      { return int32(r.payload.Attempts) }
func (r *HealthSelfHealingData) LastAttempt() *string { return r.payload.LastAttempt }
func (r *HealthSelfHealingData) NextAttempt() *string { return r.payload.NextAttempt }

type Int64 int64

func (Int64) ImplementsGraphQLType(name string) bool { return name == "Int64" }
func (v Int64) MarshalJSON() ([]byte, error)         { return []byte(strconv.FormatInt(int64(v), 10)), nil }
func (v *Int64) UnmarshalGraphQL(input interface{}) error {
	switch value := input.(type) {
	case int:
		*v = Int64(value)
	case int32:
		*v = Int64(value)
	case int64:
		*v = Int64(value)
	case float64:
		*v = Int64(value)
	case json.Number:
		parsed, err := value.Int64()
		if err != nil {
			return err
		}
		*v = Int64(parsed)
	default:
		return graphQLError("VALIDATION_FAILED", http.StatusBadRequest, "Int64 must be an integer")
	}
	return nil
}
