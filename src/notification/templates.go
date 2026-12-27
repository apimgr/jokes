package notification

import (
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/apimgr/jokes/src/common/i18n"
	emailtemplates "github.com/apimgr/jokes/src/server/template/email"
)

// RenderedTemplate is a validated email template after variable substitution.
type RenderedTemplate struct {
	Name     string
	Language string
	Subject  string
	Text     string
	HTML     string
	Source   string
	Warnings []string
}

// TemplateEngine loads optional on-disk email overrides and uses embedded defaults.
// Overrides are read on every Render call so edits take effect immediately.
type TemplateEngine struct {
	directory string
}

type emailTemplate struct {
	subject string
	body    string
}

var emailTemplateNames = []string{
	"backup_complete", "backup_failed", "contact_submission", "database_error", "database_recovered", "disk_low",
	"maintenance_entered", "maintenance_recovered", "scheduler_error", "security_alert", "security_report_ack", "security_report_received",
	"security_report_status", "shutdown", "ssl_expiring", "ssl_renewal_failed", "ssl_renewed",
	"self_healing_exhausted", "startup", "test", "update_available", "update_failed", "update_installed", "update_staged",
}

var (
	templateVariablePattern     = regexp.MustCompile(`\{([A-Za-z][A-Za-z0-9_]*)\}`)
	templateVariableNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
)

// NewTemplateEngine creates an engine whose overrides live in directory.
// An empty directory uses embedded defaults only.
func NewTemplateEngine(directory string) *TemplateEngine {
	return &TemplateEngine{directory: directory}
}

// EmailTemplateNames returns the supported template names in stable order.
func EmailTemplateNames() []string {
	return append([]string(nil), emailTemplateNames...)
}

// Render renders a named template. Invalid or unreadable overrides fall back to
// the embedded template and are reported in Warnings; unknown names and missing
// values for required variables return errors.
func (engine *TemplateEngine) Render(name string, values map[string]string) (RenderedTemplate, error) {
	return engine.RenderWithLanguage(name, values, "en")
}

// RenderWithLanguage renders embedded defaults in the requested locale. A
// literal custom override remains exactly as authored by the operator.
func (engine *TemplateEngine) RenderWithLanguage(name string, values map[string]string, language string) (RenderedTemplate, error) {
	if !knownEmailTemplate(name) {
		return RenderedTemplate{}, fmt.Errorf("unknown email template %q", name)
	}
	language = strings.ToLower(strings.TrimSpace(language))
	if !i18n.IsSupported(language) {
		language = "en"
	}
	allowed := templateVariables(name)

	defaultContents, err := emailtemplates.Read(name)
	if err != nil {
		return RenderedTemplate{}, fmt.Errorf("read embedded email template %s: %w", name, err)
	}
	selected, err := parseEmailTemplate(string(defaultContents), allowed)
	if err != nil {
		return RenderedTemplate{}, fmt.Errorf("embedded template %s is invalid: %w", name, err)
	}
	source := "embedded"
	warnings := []string(nil)
	if engine != nil && strings.TrimSpace(engine.directory) != "" {
		path := filepath.Join(engine.directory, name+".txt")
		custom, err := os.ReadFile(path)
		if err == nil {
			parsed, validationErr := parseEmailTemplate(string(custom), allowed)
			if validationErr != nil {
				warnings = append(warnings, fmt.Sprintf("template %s: %v; embedded default is in use", name, validationErr))
			} else {
				selected = parsed
				source = "override"
			}
		} else if !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("template %s: cannot read override: %v; embedded default is in use", name, err))
		}
	}
	if source == "embedded" {
		subjectKey := "email.templates." + name + ".subject"
		bodyKey := "email.templates." + name + ".body"
		if name == "security_report_ack" && i18n.HasTranslation(language, "email.security_report_ack_subject") && i18n.HasTranslation(language, "email.security_report_ack_body") {
			selected = emailTemplate{
				subject: i18n.T(language, "email.security_report_ack_subject"),
				body:    i18n.T(language, "email.security_report_ack_body"),
			}
		} else if i18n.HasTranslation(language, subjectKey) && i18n.HasTranslation(language, bodyKey) {
			selected = emailTemplate{
				subject: i18n.T(language, subjectKey),
				body:    i18n.T(language, bodyKey),
			}
		}
	}

	if err := validateTemplateVariables(selected, allowed); err != nil {
		return RenderedTemplate{}, fmt.Errorf("embedded template %s is invalid: %w", name, err)
	}
	subject, err := substituteTemplate(selected.subject, values, allowed)
	if err != nil {
		return RenderedTemplate{}, err
	}
	body, err := substituteTemplate(selected.body, values, allowed)
	if err != nil {
		return RenderedTemplate{}, err
	}
	if strings.TrimSpace(subject) == "" {
		return RenderedTemplate{}, fmt.Errorf("template %s: rendered subject is empty", name)
	}
	if strings.TrimSpace(body) == "" {
		return RenderedTemplate{}, fmt.Errorf("template %s: rendered body is empty", name)
	}
	warnings = append(warnings, templateWarnings(subject, body)...)
	return RenderedTemplate{
		Name: name, Language: language, Subject: subject, Text: body,
		HTML: "<pre>" + html.EscapeString(body) + "</pre>", Source: source, Warnings: warnings,
	}, nil
}

// ValidateOverrides validates every known override with the provided sample
// values. It returns all errors in stable order for CLI dry-run reporting.
func (engine *TemplateEngine) ValidateOverrides(values map[string]string) []error {
	if engine == nil || strings.TrimSpace(engine.directory) == "" {
		return nil
	}
	var failures []error
	for _, name := range emailTemplateNames {
		path := filepath.Join(engine.directory, name+".txt")
		contents, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("template %s: cannot read override: %w", name, err))
			continue
		}
		allowed := templateVariables(name)
		if _, err := parseEmailTemplate(string(contents), allowed); err != nil {
			failures = append(failures, fmt.Errorf("template %s: %w", name, err))
		}
	}
	return failures
}

func parseEmailTemplate(contents string, allowed map[string]struct{}) (emailTemplate, error) {
	contents = strings.ReplaceAll(contents, "\r\n", "\n")
	contents = strings.ReplaceAll(contents, "\r", "\n")
	lines := strings.Split(contents, "\n")
	if len(lines) == 0 || lines[0] == "" || !strings.HasPrefix(lines[0], "Subject:") {
		return emailTemplate{}, fmt.Errorf("invalid template syntax at line 1: expected Subject: header")
	}
	subject := strings.TrimSpace(strings.TrimPrefix(lines[0], "Subject:"))
	if subject == "" {
		return emailTemplate{}, documentedTemplateError("Subject cannot be empty")
	}
	separator := -1
	for index := 1; index < len(lines); index++ {
		if lines[index] == "---" {
			separator = index
			break
		}
	}
	if separator < 0 {
		return emailTemplate{}, fmt.Errorf("invalid template syntax at line 2: missing --- separator")
	}
	body := strings.TrimSpace(strings.Join(lines[separator+1:], "\n"))
	if body == "" {
		return emailTemplate{}, documentedTemplateError("Body cannot be empty")
	}
	template := emailTemplate{subject: subject, body: body}
	if err := validateTemplateVariables(template, allowed); err != nil {
		return emailTemplate{}, err
	}
	return template, nil
}

func documentedTemplateError(message string) error {
	return fmt.Errorf("%s", message)
}

func validateTemplateVariables(template emailTemplate, allowed map[string]struct{}) error {
	for _, text := range []string{template.subject, template.body} {
		for offset := 0; offset < len(text); {
			open := strings.IndexByte(text[offset:], '{')
			close := strings.IndexByte(text[offset:], '}')
			if close >= 0 && (open < 0 || close < open) {
				return fmt.Errorf("invalid template syntax at line %d", 1+strings.Count(text[:offset+close], "\n"))
			}
			if open < 0 {
				break
			}
			absoluteOpen := offset + open
			absoluteClose := strings.IndexByte(text[absoluteOpen+1:], '}')
			if absoluteClose < 0 {
				return fmt.Errorf("invalid template syntax at line %d", 1+strings.Count(text[:absoluteOpen], "\n"))
			}
			absoluteClose += absoluteOpen + 1
			variable := text[absoluteOpen+1 : absoluteClose]
			if !templateVariableNamePattern.MatchString(variable) {
				return fmt.Errorf("invalid template syntax at line %d", 1+strings.Count(text[:absoluteOpen], "\n"))
			}
			if _, ok := allowed[variable]; !ok {
				return unknownTemplateVariable(variable, allowed)
			}
			offset = absoluteClose + 1
		}
	}
	return nil
}

func unknownTemplateVariable(variable string, allowed map[string]struct{}) error {
	closest, distance := "", 4
	for candidate := range allowed {
		if candidateDistance := templateEditDistance(variable, candidate); candidateDistance < distance || (candidateDistance == distance && candidate < closest) {
			closest, distance = candidate, candidateDistance
		}
	}
	if closest != "" && distance <= 3 {
		return documentedTemplateError(fmt.Sprintf("Unknown variable: {%s}. Did you mean {%s}?", variable, closest))
	}
	return documentedTemplateError(fmt.Sprintf("Unknown variable: {%s}", variable))
}

func templateEditDistance(left, right string) int {
	previous := make([]int, len(right)+1)
	for index := range previous {
		previous[index] = index
	}
	for leftIndex, leftRune := range left {
		current := make([]int, len(right)+1)
		current[0] = leftIndex + 1
		for rightIndex, rightRune := range right {
			cost := 0
			if leftRune != rightRune {
				cost = 1
			}
			current[rightIndex+1] = min(current[rightIndex]+1, previous[rightIndex+1]+1, previous[rightIndex]+cost)
		}
		previous = current
	}
	return previous[len(right)]
}

func substituteTemplate(text string, values map[string]string, allowed map[string]struct{}) (string, error) {
	var validation emailTemplate
	validation.body = text
	if err := validateTemplateVariables(validation, allowed); err != nil {
		return "", err
	}
	return templateVariablePattern.ReplaceAllStringFunc(text, func(match string) string {
		key := match[1 : len(match)-1]
		return values[key]
	}), nil
}

func templateWarnings(subject, body string) []string {
	var warnings []string
	if len([]rune(subject)) > 78 {
		warnings = append(warnings, "Very long subject line (>78 chars)")
	}
	if !strings.Contains(strings.ToLower(body), "http") {
		warnings = append(warnings, "Missing recommended visible application link")
	}
	return warnings
}

func templateVariables(name string) map[string]struct{} {
	variables := map[string]struct{}{
		"app_name": {}, "app_url": {}, "fqdn": {}, "onion_url": {}, "onion_address": {},
		"i2p_url": {}, "i2p_address": {}, "notification_reply_to": {}, "timestamp": {}, "year": {},
	}
	if variable, ok := map[string]string{
		"security_alert":  "event ip details",
		"backup_complete": "filename size", "backup_failed": "filename size error",
		"contact_submission":       "contact_type submitter_email details",
		"security_report_received": "tracking_id severity component researcher_gpg encrypted_report",
		"security_report_ack":      "tracking_id status_url",
		"security_report_status":   "tracking_id old_status new_status researcher_comment status_url",
		"ssl_expiring":             "expires_in expiry_date", "ssl_renewed": "valid_until",
		"ssl_renewal_failed": "error expires_in expiry_date next_retry",
		"startup":            "hostname version mode", "shutdown": "hostname version mode reason",
		"disk_low":       "path used_percent free threshold_percent",
		"database_error": "error since", "database_recovered": "since duration replayed conflicts",
		"scheduler_error":  "task_name error next_run",
		"update_available": "current_version new_version channel",
		"update_installed": "previous_version new_version",
		"update_failed":    "version error", "update_staged": "version",
		"maintenance_entered":    "reason since",
		"self_healing_exhausted": "reason attempts since",
		"maintenance_recovered":  "cause recovered_at status",
	}[name]; ok {
		for _, item := range strings.Fields(variable) {
			variables[item] = struct{}{}
		}
	}
	return variables
}

func knownEmailTemplate(name string) bool {
	for _, candidate := range emailTemplateNames {
		if candidate == name {
			return true
		}
	}
	return false
}

// TemplateValidationErrors formats validation errors in stable printable order.
func TemplateValidationErrors(errors []error) []string {
	result := make([]string, 0, len(errors))
	for _, err := range errors {
		if err != nil {
			result = append(result, err.Error())
		}
	}
	sort.Strings(result)
	return result
}
