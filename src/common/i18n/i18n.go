package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/currency"
	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/number"
)

// Language describes one complete locale compiled into every application binary.
type Language struct {
	Code             string
	Name             string
	NativeName       string
	Direction        string
	PluralCategories []string
	Required         bool
}

// registry is the only source of supported-language metadata.
var registry = []Language{
	{Code: "en", Name: "English", NativeName: "English", Direction: "ltr", PluralCategories: []string{"one", "other"}, Required: true},
	{Code: "es", Name: "Spanish", NativeName: "Español", Direction: "ltr", PluralCategories: []string{"one", "other"}, Required: true},
	{Code: "fr", Name: "French", NativeName: "Français", Direction: "ltr", PluralCategories: []string{"one", "other"}, Required: true},
	{Code: "ar", Name: "Arabic", NativeName: "العربية", Direction: "rtl", PluralCategories: []string{"zero", "one", "two", "few", "many", "other"}, Required: true},
	{Code: "de", Name: "German", NativeName: "Deutsch", Direction: "ltr", PluralCategories: []string{"one", "other"}, Required: true},
	{Code: "it", Name: "Italian", NativeName: "Italiano", Direction: "ltr", PluralCategories: []string{"one", "many", "other"}, Required: true},
}

//go:embed locales/*.json
var locales embed.FS

type localeFile struct {
	Meta struct {
		Language   string `json:"language"`
		Name       string `json:"name"`
		NativeName string `json:"native_name"`
		Direction  string `json:"direction"`
	} `json:"meta"`
	Format struct {
		Date     string `json:"date"`
		Time     string `json:"time"`
		DateTime string `json:"datetime"`
		AM       string `json:"am"`
		PM       string `json:"pm"`
		Digits   string `json:"digits"`
	} `json:"format"`
	Messages map[string]interface{} `json:"messages"`
}

var (
	localeCache          = readLocales()
	interpolationPattern = regexp.MustCompile(`\{([a-zA-Z][a-zA-Z0-9_]*)\}`)
	pluralCategoryNames  = map[plural.Form]string{
		plural.Zero:  "zero",
		plural.One:   "one",
		plural.Two:   "two",
		plural.Few:   "few",
		plural.Many:  "many",
		plural.Other: "other",
	}
	torHostMatcherState = struct {
		sync.RWMutex
		matcher func(string) bool
	}{}
	defaultLanguageState = struct {
		sync.RWMutex
		code string
	}{code: "en"}
)

func readLocales() map[string]localeFile {
	result := make(map[string]localeFile, len(registry))
	for _, language := range registry {
		data, err := fs.ReadFile(locales, "locales/"+language.Code+".json")
		if err != nil {
			continue
		}
		var locale localeFile
		if json.Unmarshal(data, &locale) == nil && locale.Meta.Language == language.Code {
			result[language.Code] = locale
		}
	}
	return result
}

// SupportedLanguages returns the canonical registry without exposing mutable slices.
func SupportedLanguages() []Language {
	result := make([]Language, len(registry))
	for index, language := range registry {
		result[index] = language
		result[index].PluralCategories = append([]string(nil), language.PluralCategories...)
	}
	return result
}

// RequiredLanguages returns the baseline locale codes projects may not disable.
func RequiredLanguages() []string {
	result := make([]string, 0, len(registry))
	for _, language := range registry {
		if language.Required {
			result = append(result, language.Code)
		}
	}
	return result
}

// IsSupported reports whether a complete embedded language is registered.
func IsSupported(code string) bool {
	_, ok := languageByCode(code)
	return ok
}

// SetDefaultLanguage updates the supported fallback used when a request has no
// explicit language preference.
func SetDefaultLanguage(code string) {
	code = supportedCode(code)
	if code == "" {
		code = "en"
	}
	defaultLanguageState.Lock()
	defaultLanguageState.code = code
	defaultLanguageState.Unlock()
}

func configuredDefaultLanguage() string {
	defaultLanguageState.RLock()
	defer defaultLanguageState.RUnlock()
	if defaultLanguageState.code == "" {
		return "en"
	}
	return defaultLanguageState.code
}

// LocaleJSON returns the raw embedded locale document for browser translations.
func LocaleJSON(code string) ([]byte, bool) {
	code = supportedCode(code)
	if code == "" {
		return nil, false
	}
	data, err := fs.ReadFile(locales, "locales/"+code+".json")
	return data, err == nil
}

// Direction returns the registered text direction, defaulting to left-to-right.
func Direction(code string) string {
	language, ok := languageByCode(code)
	if !ok || language.Direction == "" {
		return "ltr"
	}
	return language.Direction
}

// ResolveLanguage applies query, cookie, Accept-Language, then the configured default.
func ResolveLanguage(query, cookie, accept string) string {
	if strings.TrimSpace(query) != "" {
		return supportedOrEnglish(query)
	}
	if strings.TrimSpace(cookie) != "" {
		if supported := supportedCode(cookie); supported != "" {
			return supported
		}
	}
	for _, candidate := range parseAcceptLanguage(accept) {
		if supported := supportedCode(candidate); supported != "" {
			return supported
		}
	}
	return configuredDefaultLanguage()
}

// T translates a key, falling back to English and then to a localized missing-key message.
func T(language, key string) string {
	if message := lookup(language, key); message != "" {
		return message
	}
	if message := lookup("en", key); message != "" {
		return message
	}
	if message := lookup("en", "common.translation_unavailable"); message != "" {
		return message
	}
	return "Translation unavailable"
}

// HasTranslation reports whether a key exists in the requested locale or English fallback.
func HasTranslation(language, key string) bool {
	return lookup(language, key) != "" || lookup("en", key) != ""
}

// TranslateFormat substitutes named values literally; translations are never format strings.
func TranslateFormat(language, key string, values map[string]string) string {
	message := T(language, key)
	for name, value := range values {
		message = strings.ReplaceAll(message, "{"+name+"}", value)
	}
	return message
}

// TranslatePlural selects a CLDR category and falls back to the locale's other form.
func TranslatePlural(language, key string, count int) string {
	code := supportedOrEnglish(language)
	locale, ok := localeCache[code]
	if !ok {
		return T(code, key)
	}
	plural, ok := lookupValue(locale.Messages, key).(map[string]interface{})
	if !ok {
		return T(code, key)
	}
	category := pluralCategory(code, count)
	if message, ok := plural[category].(string); ok && message != "" {
		return strings.ReplaceAll(message, "{count}", FormatInteger(int64(count), code))
	}
	if message, ok := plural["other"].(string); ok && message != "" {
		return strings.ReplaceAll(message, "{count}", FormatInteger(int64(count), code))
	}
	return T("en", key)
}

// TranslatePluralNumber selects a CLDR category for a non-negative decimal value.
func TranslatePluralNumber(language, key string, value float64, formatted string) string {
	code := supportedOrEnglish(language)
	locale, ok := localeCache[code]
	if !ok {
		return T(code, key)
	}
	forms, ok := lookupValue(locale.Messages, key).(map[string]interface{})
	if !ok {
		return T(code, key)
	}
	category := pluralCategoryNumber(code, value)
	message, ok := forms[category].(string)
	if !ok || message == "" {
		category = "other"
		message, ok = forms["other"].(string)
	}
	if !ok || message == "" {
		return T("en", key)
	}
	return TranslateFormat(code, key+"."+category, map[string]string{"count": formatted})
}

// FormatDate formats a date with the locale's embedded Go reference-time layout.
func FormatDate(value time.Time, lang string) string {
	return FormatDateInZone(value, lang, serverTimezone())
}

// FormatClock formats a time of day with the locale's embedded Go reference-time layout.
func FormatClock(value time.Time, lang string) string {
	return FormatClockInZone(value, lang, serverTimezone())
}

// FormatDateInZone formats a date after converting it to the requested IANA timezone.
func FormatDateInZone(value time.Time, lang, zone string) string {
	return formatTimeLayout(value.In(loadLocation(zone)), lang, func(locale localeFile) string { return locale.Format.Date })
}

// FormatDateForRequest formats a date in UTC for Tor hostnames and in the server zone otherwise.
func FormatDateForRequest(request *http.Request, value time.Time, lang string) string {
	return FormatDateInZone(value, lang, requestTimezone(request))
}

// FormatClockInZone formats a time of day after converting it to the requested IANA timezone.
func FormatClockInZone(value time.Time, lang, zone string) string {
	return formatTimeLayout(value.In(loadLocation(zone)), lang, func(locale localeFile) string { return locale.Format.Time })
}

// FormatClockForRequest formats a time of day in the request's selected timezone.
func FormatClockForRequest(request *http.Request, value time.Time, lang string) string {
	return FormatClockInZone(value, lang, requestTimezone(request))
}

// FormatTimeInZone formats a complete timestamp in an explicit IANA timezone.
func FormatTimeInZone(value time.Time, lang, zone string) string {
	return formatTimeLayout(value.In(loadLocation(zone)), lang, func(locale localeFile) string { return locale.Format.DateTime })
}

// FormatTime formats a timestamp in UTC for Tor hostnames and in the configured server zone otherwise.
func FormatTime(request *http.Request, value time.Time, lang string) string {
	return FormatTimeInZone(value, lang, requestTimezone(request))
}

// TimeInRequestZone converts a timestamp using the request's selected zone or the configured server zone.
func TimeInRequestZone(request *http.Request, value time.Time) time.Time {
	return value.In(loadLocation(requestTimezone(request)))
}

func requestTimezone(request *http.Request) string {
	if isTorRequest(request) {
		return "UTC"
	}
	return serverTimezone()
}

// SetTorHostMatcher installs the server's published-onion matcher for request-aware formatting.
func SetTorHostMatcher(matcher func(string) bool) {
	torHostMatcherState.Lock()
	torHostMatcherState.matcher = matcher
	torHostMatcherState.Unlock()
}

func serverTimezone() string {
	if zone := strings.TrimSpace(os.Getenv("TZ")); zone != "" {
		return zone
	}
	return "America/New_York"
}

// ConfiguredServerTimezone returns the configured server timezone or its documented default.
func ConfiguredServerTimezone() string {
	return serverTimezone()
}

func loadLocation(zone string) *time.Location {
	if strings.TrimSpace(zone) == "" {
		return time.UTC
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return time.UTC
	}
	return location
}

func isTorRequest(request *http.Request) bool {
	if request == nil {
		return false
	}
	host := strings.TrimSpace(request.Host)
	if host == "" && request.URL != nil {
		host = request.URL.Host
	}
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	torHostMatcherState.RLock()
	matcher := torHostMatcherState.matcher
	torHostMatcherState.RUnlock()
	if matcher != nil {
		return matcher(host)
	}
	return false
}

func formatTimeLayout(value time.Time, lang string, selectLayout func(localeFile) string) string {
	code := supportedOrEnglish(lang)
	locale := localeCache[code]
	layout := selectLayout(locale)
	if layout == "" {
		layout = selectLayout(localeCache["en"])
	}
	formatted := value.Format(layout)
	formatted = strings.ReplaceAll(formatted, "AM", locale.Format.AM)
	formatted = strings.ReplaceAll(formatted, "PM", locale.Format.PM)
	return localizeDigits(formatted, locale.Format.Digits)
}

// FormatNumber formats a decimal number with locale-specific separators.
func FormatNumber(value float64, lang string) string {
	tag := languageTag(lang)
	return normalizeNumberSpacing(message.NewPrinter(tag).Sprint(number.Decimal(value)), tag)
}

// FormatInteger formats an integer with locale-specific grouping separators.
func FormatInteger(value int64, lang string) string {
	tag := languageTag(lang)
	return normalizeNumberSpacing(message.NewPrinter(tag).Sprint(number.Decimal(value)), tag)
}

// FormatPercent formats a fractional value as a locale-aware percentage.
func FormatPercent(value float64, lang string) string {
	tag := languageTag(lang)
	return normalizeNumberSpacing(message.NewPrinter(tag).Sprint(number.Percent(value, number.MaxFractionDigits(1))), tag)
}

// FormatCurrency formats a value using the requested ISO 4217 currency code.
func FormatCurrency(value float64, code, lang string) (string, error) {
	unit, err := currency.ParseISO(strings.TrimSpace(code))
	if err != nil {
		return "", fmt.Errorf("parse currency code: %w", err)
	}
	tag := languageTag(lang)
	return normalizeNumberSpacing(message.NewPrinter(tag).Sprint(currency.Symbol.Default(unit)(value)), tag), nil
}

func normalizeNumberSpacing(value string, tag language.Tag) string {
	if tag == language.French {
		return strings.ReplaceAll(value, "\u00a0", "\u202f")
	}
	return value
}

func languageTag(lang string) language.Tag {
	tag, err := language.Parse(supportedOrEnglish(lang))
	if err != nil {
		return language.English
	}
	return tag
}

func localizeDigits(value, digits string) string {
	digitRunes := []rune(digits)
	if len(digitRunes) != 10 || digits == "0123456789" {
		return value
	}
	var result strings.Builder
	for _, char := range value {
		if char >= '0' && char <= '9' {
			result.WriteRune(digitRunes[char-'0'])
		} else {
			result.WriteRune(char)
		}
	}
	return result.String()
}

// ValidateLocales checks registry coverage and exact translation-key parity.
func ValidateLocales() error {
	entries, err := fs.ReadDir(locales, "locales")
	if err != nil {
		return fmt.Errorf("read embedded locales: %w", err)
	}
	if len(entries) != len(registry) {
		return fmt.Errorf("embedded locale count %d does not match registry count %d", len(entries), len(registry))
	}
	english, ok := localeCache["en"]
	if !ok {
		return fmt.Errorf("english locale is missing or invalid")
	}
	want := flattenKeys(english.Messages, "")
	for _, language := range registry {
		locale, ok := localeCache[language.Code]
		if !ok {
			return fmt.Errorf("registered locale %s is missing or invalid", language.Code)
		}
		got := flattenKeys(locale.Messages, "")
		if !sameStrings(want, got) {
			return fmt.Errorf("locale %s has translation keys that differ from en", language.Code)
		}
		if locale.Meta.Direction != language.Direction || locale.Meta.NativeName != language.NativeName || locale.Meta.Name != language.Name {
			return fmt.Errorf("locale %s metadata does not match the language registry", language.Code)
		}
		if locale.Format.Date == "" || locale.Format.Time == "" || locale.Format.DateTime == "" || len([]rune(locale.Format.Digits)) != 10 {
			return fmt.Errorf("locale %s has incomplete date, time or digit formatting metadata", language.Code)
		}
		if err := validateMessageTree(locale.Messages, ""); err != nil {
			return fmt.Errorf("locale %s: %w", language.Code, err)
		}
		if err := validatePluralMessages(english.Messages, locale.Messages, language); err != nil {
			return fmt.Errorf("locale %s: %w", language.Code, err)
		}
		if !samePlaceholders(english.Messages, locale.Messages, want) {
			return fmt.Errorf("locale %s has interpolation variables that differ from en", language.Code)
		}
	}
	return nil
}

func validatePluralMessages(english, translated map[string]interface{}, language Language) error {
	for _, key := range flattenKeys(english, "") {
		if !strings.HasPrefix(key, "plurals.") {
			continue
		}
		englishForms, ok := lookupValue(english, key).(map[string]interface{})
		if !ok || !isPluralFormMap(englishForms) {
			continue
		}
		forms, ok := lookupValue(translated, key).(map[string]interface{})
		if !ok {
			return fmt.Errorf("plural message %s is missing", key)
		}
		allowed := make(map[string]struct{}, len(language.PluralCategories)+1)
		for _, category := range language.PluralCategories {
			allowed[category] = struct{}{}
		}
		allowed["zero"] = struct{}{}
		for category := range forms {
			if _, exists := allowed[category]; !exists {
				return fmt.Errorf("plural message %s has unsupported category %s", key, category)
			}
		}
		for _, category := range language.PluralCategories {
			if _, exists := forms[category].(string); !exists {
				return fmt.Errorf("plural message %s is missing category %s", key, category)
			}
		}
		wantPlaceholders := pluralPlaceholders(englishForms["other"].(string))
		for category, value := range forms {
			message, ok := value.(string)
			if !ok || !sameStrings(wantPlaceholders, pluralPlaceholders(message)) {
				return fmt.Errorf("plural message %s category %s has different non-count placeholders", key, category)
			}
		}
	}
	return nil
}

func pluralPlaceholders(message string) []string {
	var names []string
	for _, match := range interpolationPattern.FindAllStringSubmatch(message, -1) {
		if match[1] != "count" {
			names = append(names, match[1])
		}
	}
	sort.Strings(names)
	return names
}

func validateMessageTree(messages map[string]interface{}, prefix string) error {
	for key, value := range messages {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		switch nested := value.(type) {
		case map[string]interface{}:
			if err := validateMessageTree(nested, path); err != nil {
				return err
			}
		case string:
			if strings.TrimSpace(nested) == "" {
				return fmt.Errorf("translation %s is empty", path)
			}
		default:
			return fmt.Errorf("translation %s must be text or a plural map", path)
		}
	}
	return nil
}

func samePlaceholders(english, translated map[string]interface{}, keys []string) bool {
	for _, key := range keys {
		left := interpolationPattern.FindAllStringSubmatch(lookupString(english, key), -1)
		right := interpolationPattern.FindAllStringSubmatch(lookupString(translated, key), -1)
		if len(left) != len(right) {
			return false
		}
		leftNames := make([]string, len(left))
		rightNames := make([]string, len(right))
		for index := range left {
			leftNames[index] = left[index][1]
			rightNames[index] = right[index][1]
		}
		sort.Strings(leftNames)
		sort.Strings(rightNames)
		if !sameStrings(leftNames, rightNames) {
			return false
		}
	}
	return true
}

func lookupString(messages map[string]interface{}, key string) string {
	value, _ := lookupValue(messages, key).(string)
	return value
}

func lookup(language, key string) string {
	code := supportedCode(language)
	if code == "" {
		return ""
	}
	message, _ := lookupValue(localeCache[code].Messages, key).(string)
	return message
}

func lookupValue(messages map[string]interface{}, key string) interface{} {
	var value interface{} = messages
	for _, part := range strings.Split(key, ".") {
		mapping, ok := value.(map[string]interface{})
		if !ok {
			return nil
		}
		value = mapping[part]
	}
	return value
}

func languageByCode(code string) (Language, bool) {
	code = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(code, "_", "-")))
	if index := strings.IndexByte(code, '-'); index >= 0 {
		code = code[:index]
	}
	for _, language := range registry {
		if language.Code == code {
			if _, ok := localeCache[code]; ok {
				return language, true
			}
		}
	}
	return Language{}, false
}

func supportedCode(code string) string {
	language, ok := languageByCode(code)
	if !ok {
		return ""
	}
	return language.Code
}

func supportedOrEnglish(code string) string {
	if supported := supportedCode(code); supported != "" {
		return supported
	}
	return "en"
}

func parseAcceptLanguage(header string) []string {
	type preference struct {
		code  string
		q     float64
		order int
	}
	items := make([]preference, 0)
	for index, field := range strings.Split(header, ",") {
		parts := strings.Split(strings.TrimSpace(field), ";")
		code := strings.TrimSpace(parts[0])
		if code == "" || code == "*" {
			continue
		}
		quality := 1.0
		for _, parameter := range parts[1:] {
			name, value, found := strings.Cut(strings.TrimSpace(parameter), "=")
			if found && strings.EqualFold(name, "q") {
				parsed, err := strconv.ParseFloat(value, 64)
				if err != nil || parsed < 0 || parsed > 1 {
					quality = 0
				} else {
					quality = parsed
				}
			}
		}
		if quality > 0 {
			items = append(items, preference{code: code, q: quality, order: index})
		}
	}
	sort.SliceStable(items, func(left, right int) bool { return items[left].q > items[right].q })
	result := make([]string, len(items))
	for index, item := range items {
		result[index] = item.code
	}
	return result
}

func pluralCategory(languageCode string, count int) string {
	tag, err := language.Parse(languageCode)
	if err != nil {
		tag = language.English
	}
	count %= 10_000_000
	if count < 0 {
		count = -count
	}
	if languageCode == "it" && count >= 1_000_000 && count%1_000_000 == 0 {
		return "many"
	}
	form := plural.Cardinal.MatchPlural(tag, count, 0, 0, 0, 0)
	if category, ok := pluralCategoryNames[form]; ok {
		return category
	}
	return "other"
}

func pluralCategoryNumber(languageCode string, value float64) string {
	if value < 0 {
		value = -value
	}
	if languageCode == "it" && value >= 1_000_000 && math.Trunc(value) == value && math.Mod(value, 1_000_000) == 0 {
		return "many"
	}
	text := strconv.FormatFloat(value, 'f', -1, 64)
	whole, fraction, hasFraction := strings.Cut(text, ".")
	integer, _ := strconv.Atoi(whole)
	visibleDigits, trimmedVisibleDigits, fractionalDigits, trimmedDigits := 0, 0, 0, 0
	if hasFraction {
		visibleDigits = len(fraction)
		fractionalDigits, _ = strconv.Atoi(fraction)
		trimmed := strings.TrimRight(fraction, "0")
		trimmedVisibleDigits = len(trimmed)
		trimmedDigits, _ = strconv.Atoi(trimmed)
	}
	tag := languageTag(languageCode)
	form := plural.Cardinal.MatchPlural(tag, integer, visibleDigits, trimmedVisibleDigits, fractionalDigits, trimmedDigits)
	if category, ok := pluralCategoryNames[form]; ok {
		return category
	}
	return "other"
}

func flattenKeys(value map[string]interface{}, prefix string) []string {
	keys := make([]string, 0)
	for name, child := range value {
		key := name
		if prefix != "" {
			key = prefix + "." + name
		}
		if nested, ok := child.(map[string]interface{}); ok {
			if strings.HasPrefix(key, "plurals.") && isPluralFormMap(nested) {
				keys = append(keys, key)
				continue
			}
			keys = append(keys, flattenKeys(nested, key)...)
		} else {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func isPluralFormMap(values map[string]interface{}) bool {
	if len(values) == 0 {
		return false
	}
	for _, value := range values {
		if _, ok := value.(string); !ok {
			return false
		}
	}
	return true
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
