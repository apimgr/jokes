package app

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/notification"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	"github.com/apimgr/jokes/src/server"
	routes "github.com/apimgr/jokes/src/server/route"
)

var emailTransportState struct {
	sync.RWMutex
	transport *notification.SMTP
	webhooks  *notification.WebhookDispatcher
}

func activeEmailTransport() *notification.SMTP {
	emailTransportState.RLock()
	defer emailTransportState.RUnlock()
	return emailTransportState.transport
}

func applyPublicContactSettings(configuration *config.ServerConfig) {
	if configuration == nil {
		server.SetContactCaptchaProvider("simple", "", "")
		routes.SetContactCaptchaProvider("simple")
		return
	}
	captcha := configuration.Server.Pages.Contact
	server.SetContactAntispamConfig(captcha.Antispam)
	server.SetContactCaptchaProvider(captcha.Captcha, captcha.CaptchaSiteKey, captcha.CaptchaSecretKey)
	routes.SetContactCaptchaProvider(captcha.Captcha)
	contact := configuration.Contact
	server.SetDPOContact(contact.DPO.Name, contact.DPO.Email, contact.General.Email)
	abuseEmail := strings.TrimSpace(contact.Abuse.Email)
	if abuseEmail == "" {
		abuseEmail = strings.TrimSpace(contact.General.Email)
	}
	server.SetContactAbuseEmail(abuseEmail)
}

func configureEmail(configuration *config.ServerConfig) {
	if configuration == nil {
		return
	}
	emailTransportState.Lock()
	emailTransportState.transport = nil
	emailTransportState.webhooks = notification.NewWebhookDispatcher(nil)
	emailTransportState.Unlock()
	server.SetContactDelivery(nil)
	server.SetSecurityReportNotifier(nil)
	server.SetContactDelivery(deliverContactEmail)
	server.SetSecurityReportNotifier(deliverSecurityReportEmail)
	if !configuration.Server.Notifications.Enabled {
		log.Printf("INFO email.configured=false")
		return
	}
	if unavailableEmailFQDN(configuration.Server.FQDN) {
		log.Printf("WARN email is disabled because server.fqdn is unavailable")
		log.Printf("INFO email.configured=false")
		return
	}

	settings := configuration.Server.Notifications.Email
	smtpConfig := settings.SMTP
	if strings.TrimSpace(smtpConfig.Host) == "" {
		var found bool
		smtpConfig, found = detectSMTP(settings.SMTP, settings.From, settings.ReplyTo, configuration.Server.FQDN)
		if !found {
			log.Printf("INFO email.configured=false")
			return
		}
		configuration.Server.Notifications.Email.SMTP.Host = smtpConfig.Host
		configuration.Server.Notifications.Email.SMTP.Port = smtpConfig.Port
	}
	if smtpConfig.TLS != "none" && privateSMTPHost(smtpConfig.Host) {
		log.Printf("INFO SMTP host %s is a private address: TLS certificate verification skipped", smtpConfig.Host)
	}
	transport := notification.NewSMTP(notification.SMTPConfig{
		Host: smtpConfig.Host, Port: smtpConfig.Port, Username: smtpConfig.Username,
		Password: smtpConfig.Password, TLS: smtpConfig.TLS, FromName: settings.From.Name,
		FromEmail: settings.From.Email, ReplyTo: settings.ReplyTo, FQDN: configuration.Server.FQDN,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := transport.TestConnection(ctx)
	cancel()
	if err != nil {
		log.Printf("WARN SMTP connection test failed; email features are disabled: %v", err)
		log.Printf("INFO email.configured=false")
		return
	}
	log.Printf("INFO email.configured=true smtp=%s:%d", smtpConfig.Host, smtpConfig.Port)
	if strings.TrimSpace(configuration.Contact.Admin.Email) == "" {
		log.Printf("WARN contact.admin.email is empty; email notifications are disabled")
		return
	}
	emailTransportState.Lock()
	emailTransportState.transport = transport
	emailTransportState.Unlock()
}

func unavailableEmailFQDN(value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || strings.EqualFold(value, "localhost")
}

func privateSMTPHost(host string) bool {
	address, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	if address.Is4In6() {
		address = address.Unmap()
	}
	shared := netip.MustParsePrefix("100.64.0.0/10")
	return address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || shared.Contains(address)
}

func activeWebhookDispatcher() *notification.WebhookDispatcher {
	emailTransportState.RLock()
	defer emailTransportState.RUnlock()
	return emailTransportState.webhooks
}

func deliverWebhookSummary(configuration *config.ServerConfig, role, eventType, subject, body, severity, trackingID string) bool {
	return deliverWebhookSummaryWithTimeout(configuration, role, eventType, subject, body, severity, trackingID, 15*time.Second)
}

func deliverWebhookSummaryWithTimeout(configuration *config.ServerConfig, role, eventType, subject, body, severity, trackingID string, timeout time.Duration) bool {
	dispatcher := activeWebhookDispatcher()
	if configuration == nil || dispatcher == nil || timeout <= 0 {
		return false
	}
	deadline := time.Now().Add(timeout)
	endpoints := configuration.Contact.ResolveContactWebhookEndpoints(role)
	delivered := false
	for _, endpoint := range endpoints {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		if ctx.Err() != nil {
			cancel()
			break
		}
		webhookEndpoint := notification.WebhookEndpoint{
			Transport: endpoint.Transport, URL: endpoint.URL, Secret: endpoint.Secret,
		}
		webhookEvent := notification.WebhookEvent{
			Role: role, Event: eventType, Subject: subject, Body: body, Severity: severity,
			Timestamp: time.Now().UTC(), ProjectName: ProjectName,
			Version: Version, AppURL: "https://" + configuration.Server.FQDN,
			TrackingID: trackingID,
		}
		var err error
		if eventType == "shutdown" {
			err = dispatcher.Deliver(ctx, webhookEndpoint, webhookEvent)
			if err != nil {
				log.Printf("WARN notify.webhook_failed role_transport=%s error=%q", role+"."+endpoint.Transport, err.Error())
			}
		} else {
			err = dispatcher.DeliverWithRetry(ctx, webhookEndpoint, webhookEvent)
		}
		cancel()
		if err != nil {
			continue
		}
		delivered = true
	}
	return delivered
}

func notifyOperatorEvent(eventType, subject, body, severity string) {
	notifyOperatorEventWithDetails(eventType, subject, body, severity, nil)
}

func notifyOperatorEventWithDetails(eventType, subject, body, severity string, details map[string]any) {
	category := "system"
	if prefix, _, ok := strings.Cut(eventType, "."); ok {
		category = prefix
	}
	result := "success"
	if severity == "error" || severity == "critical" || eventType == "scheduler.task_failed" {
		result = "failure"
	}
	auditDetails := make(map[string]any, len(details)+1)
	for key, value := range details {
		auditDetails[key] = value
	}
	auditDetails["notification"] = true
	recordAuditEvent(eventType, category, severity, result, auditDetails)
	notifyOperatorDelivery(eventType, subject, body, severity, details)
}

func notifyOperatorDelivery(eventType, subject, body, severity string, details map[string]any) {
	configuration := currentConfig()
	if configuration == nil {
		return
	}
	timeout := operatorNotificationTimeout(eventType)
	deadline := time.Now().Add(timeout)
	deliverWebhookSummaryWithTimeout(configuration, "admin", eventType, subject, body, severity, "", timeout)
	if !emailNotificationEnabled(configuration, eventType, severity) {
		return
	}
	transport := activeEmailTransport()
	to := configuration.Contact.ResolveContactEmail("admin")
	if transport == nil || to == "" {
		return
	}
	rendered, err := renderOperatorEmailWithDetails(configuration, eventType, subject, body, details)
	if err != nil {
		log.Printf("WARN notify.email_template_failed event=%s error=%v", eventType, err)
		return
	}
	for _, warning := range rendered.Warnings {
		log.Printf("WARN %s", warning)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := transport.Send(ctx, notification.Message{To: to, Subject: rendered.Subject, Text: rendered.Text, HTML: rendered.HTML}); err != nil {
		log.Printf("WARN notify.email_failed event=%s", eventType)
	}
}

func operatorNotificationTimeout(eventType string) time.Duration {
	if eventType == "shutdown" {
		return 5 * time.Second
	}
	return 15 * time.Second
}

func emailNotificationEnabled(configuration *config.ServerConfig, eventType, severity string) bool {
	if configuration == nil {
		return false
	}
	key := ""
	defaultEnabled := false
	switch eventType {
	case "server.maintenance_entered", "server.self_healing_exhausted", "server.maintenance_recovered":
		return true
	case "startup", "shutdown":
		key = eventType
	case "backup.complete", "backup.completed":
		key, defaultEnabled = "backup_complete", false
	case "backup.failed", "backup_failed":
		key, defaultEnabled = "backup_failed", true
	case "disk_low":
		return configuration.Server.Notifications.DiskLow.Enabled
	case "ssl.expiring":
		key, defaultEnabled = "ssl_expiring", true
	case "ssl.renewed":
		key, defaultEnabled = "ssl_renewed", false
	case "ssl.renewal_failed":
		key, defaultEnabled = "ssl_renewal_failed", true
	case "scheduler.task_failed", "scheduler.failed", "scheduler_error":
		key, defaultEnabled = "scheduler_error", true
	case "database.error":
		key, defaultEnabled = "database_error", true
	case "database.recovered", "database_recovered":
		key, defaultEnabled = "database_recovered", true
	case "security.alert", "security_alert":
		key, defaultEnabled = "security_alert", true
	case "update.available":
		key, defaultEnabled = "update_available", false
	case "update.installed":
		key, defaultEnabled = "update_installed", true
	case "update.failed":
		key, defaultEnabled = "update_failed", true
	case "update.staged":
		key, defaultEnabled = "update_staged", true
	default:
		if severity == "error" || severity == "critical" {
			key, defaultEnabled = strings.ReplaceAll(eventType, ".", "_"), true
		} else {
			return false
		}
	}
	if enabled, exists := configuration.Server.Notifications.Email.Events[key]; exists {
		return enabled
	}
	return defaultEnabled
}

func renderOperatorEmail(configuration *config.ServerConfig, eventType, subject, body string) (notification.RenderedTemplate, error) {
	return renderOperatorEmailWithDetails(configuration, eventType, subject, body, nil)
}

func renderOperatorEmailWithDetails(configuration *config.ServerConfig, eventType, subject, body string, details map[string]any) (notification.RenderedTemplate, error) {
	templateName := "security_alert"
	values := map[string]string{
		"event": subject + " (" + eventType + ")", "details": body,
		"error": body, "task_name": eventType,
	}
	for name, value := range details {
		if text, ok := value.(string); ok {
			values[name] = text
			continue
		}
		if number, ok := value.(int); ok {
			values[name] = strconv.Itoa(number)
		}
	}
	switch eventType {
	case "server.maintenance_entered":
		templateName = "maintenance_entered"
		if values["since"] == "" {
			values["since"] = time.Now().UTC().Format(time.RFC3339)
		}
	case "server.self_healing_exhausted":
		templateName = "self_healing_exhausted"
	case "server.maintenance_recovered":
		templateName = "maintenance_recovered"
		if values["cause"] == "" {
			values["cause"] = "self_healing"
		}
		if values["recovered_at"] == "" {
			values["recovered_at"] = time.Now().UTC().Format(time.RFC3339)
		}
		if values["status"] == "" {
			values["status"] = "healthy"
		}
		language := emailNotificationLanguageFor(configuration, "")
		for field, key := range map[string]string{
			"cause":  "health.maintenance_cause." + values["cause"],
			"status": "health.status." + values["status"],
		} {
			if i18n.HasTranslation(language, key) {
				values[field] = i18n.T(language, key)
			}
		}
	case "startup":
		templateName = "startup"
	case "shutdown":
		templateName = "shutdown"
		values["reason"] = body
	case "backup.complete", "backup.completed":
		templateName = "backup_complete"
	case "backup.failed", "backup_failed":
		templateName = "backup_failed"
	case "disk_low":
		templateName = "disk_low"
		if used, diskPath, free, threshold, ok := parseDiskLowNotification(body); ok {
			values["used_percent"] = used
			values["path"] = diskPath
			values["free"] = free
			values["threshold_percent"] = threshold
		}
	case "ssl.expiring":
		templateName = "ssl_expiring"
	case "ssl.renewed":
		templateName = "ssl_renewed"
	case "ssl.renewal_failed":
		templateName = "ssl_renewal_failed"
	case "scheduler.task_failed", "scheduler.failed", "scheduler_error":
		templateName = "scheduler_error"
	case "database.error":
		templateName = "database_error"
	case "database.recovered", "database_recovered":
		templateName = "database_recovered"
	case "update.available":
		templateName = "update_available"
	case "update.installed":
		templateName = "update_installed"
	case "update.failed":
		templateName = "update_failed"
	case "update.staged":
		templateName = "update_staged"
	}
	return renderConfiguredEmail(configuration, templateName, values)
}

func renderConfiguredEmail(configuration *config.ServerConfig, templateName string, values map[string]string) (notification.RenderedTemplate, error) {
	return renderConfiguredEmailWithLanguage(configuration, templateName, values, "")
}

func renderConfiguredEmailWithLanguage(configuration *config.ServerConfig, templateName string, values map[string]string, requestedLanguage string) (notification.RenderedTemplate, error) {
	language := emailNotificationLanguageFor(configuration, requestedLanguage)
	merged := emailTemplateGlobalValues(configuration, language)
	for name, value := range values {
		merged[name] = value
	}
	formatEmailTimestampValues(merged, language)
	engine := notification.NewTemplateEngine(filepath.Join(paths.GetConfigDir(), "template", "email"))
	rendered, err := engine.RenderWithLanguage(templateName, merged, language)
	if err != nil {
		return notification.RenderedTemplate{}, err
	}
	return rendered, nil
}

func emailNotificationLanguage(configuration *config.ServerConfig) string {
	if configuration == nil {
		return "en"
	}
	settings := configuration.Server.I18n
	language := strings.ToLower(strings.TrimSpace(settings.DefaultLanguage))
	if !i18n.IsSupported(language) {
		return "en"
	}
	for _, available := range settings.AvailableLanguages {
		if strings.EqualFold(strings.TrimSpace(available), language) {
			return language
		}
	}
	return "en"
}

func emailNotificationLanguageFor(configuration *config.ServerConfig, requestedLanguage string) string {
	requestedLanguage = strings.ToLower(strings.TrimSpace(requestedLanguage))
	if requestedLanguage == "" {
		return emailNotificationLanguage(configuration)
	}
	if configuration == nil || !i18n.IsSupported(requestedLanguage) {
		return "en"
	}
	for _, available := range configuration.Server.I18n.AvailableLanguages {
		if strings.EqualFold(strings.TrimSpace(available), requestedLanguage) {
			return requestedLanguage
		}
	}
	return "en"
}

func emailTemplateGlobalValues(configuration *config.ServerConfig, language string) map[string]string {
	appName := strings.TrimSpace(configuration.Server.Title)
	if appName == "" {
		appName = ProjectName
	}
	fqdn := strings.TrimSpace(configuration.Server.FQDN)
	appURL := ""
	if fqdn != "" {
		appURL = "https://" + fqdn
	}
	now := time.Now().UTC()
	return map[string]string{
		"app_name": appName, "app_url": appURL, "fqdn": fqdn,
		"onion_url": "", "onion_address": "", "i2p_url": "", "i2p_address": "",
		"notification_reply_to": configuration.Server.Notifications.Email.ReplyTo,
		"timestamp":             i18n.FormatTimeInZone(now, language, i18n.ConfiguredServerTimezone()), "year": strconv.Itoa(now.Year()),
		"hostname": fqdn, "version": effectiveVersion(), "mode": configuration.Server.Mode,
	}
}

func formatEmailTimestampValues(values map[string]string, language string) {
	zone := i18n.ConfiguredServerTimezone()
	for name, value := range values {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			values[name] = i18n.FormatTimeInZone(parsed, language, zone)
			continue
		}
		if parsed, err := time.Parse(time.DateOnly, value); err == nil {
			values[name] = i18n.FormatDateInZone(parsed, language, zone)
		}
	}
}

func parseDiskLowNotification(body string) (used, diskPath, free, threshold string, ok bool) {
	remaining, found := strings.CutPrefix(body, "Disk usage is ")
	if !found {
		return "", "", "", "", false
	}
	used, remaining, found = strings.Cut(remaining, "% at ")
	if !found {
		return "", "", "", "", false
	}
	diskPath, remaining, found = strings.Cut(remaining, ". Free space: ")
	if !found {
		return "", "", "", "", false
	}
	free, threshold, found = strings.Cut(remaining, ". Alert threshold: ")
	if !found {
		return "", "", "", "", false
	}
	threshold = strings.TrimSuffix(threshold, "%.\n")
	threshold = strings.TrimSuffix(threshold, "%.")
	if used == "" || diskPath == "" || free == "" || threshold == "" {
		return "", "", "", "", false
	}
	return used, diskPath, free, threshold, true
}

func detectSMTP(settings config.EmailSMTPConfig, from config.EmailFromConfig, replyTo, fqdn string) (config.EmailSMTPConfig, bool) {
	deadline := time.Now().Add(5 * time.Second)
	for _, host := range smtpCandidateHosts(fqdn) {
		for _, port := range []int{25, 465, 587} {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return config.EmailSMTPConfig{}, false
			}
			candidate := notification.NewSMTP(notification.SMTPConfig{
				Host: host, Port: port, TLS: "auto", FromName: from.Name, FromEmail: from.Email,
				ReplyTo: replyTo, FQDN: fqdn, Timeout: min(remaining, 750*time.Millisecond),
			})
			ctx, cancel := context.WithTimeout(context.Background(), remaining)
			err := candidate.TestConnection(ctx)
			cancel()
			if err == nil {
				settings.Host, settings.Port = host, port
				return settings, true
			}
		}
	}
	return config.EmailSMTPConfig{}, false
}

func smtpCandidateHosts(fqdn string) []string {
	var hosts []string
	add := func(value string) {
		value = strings.TrimSpace(strings.Trim(value, "[]"))
		if value == "" {
			return
		}
		for _, existing := range hosts {
			if strings.EqualFold(existing, value) {
				return
			}
		}
		hosts = append(hosts, value)
	}
	add("127.0.0.1")
	add("172.17.0.1")
	add(defaultGatewayIPv4())
	add(fqdn)
	add(globalIPv4())
	if fqdn = strings.TrimSpace(fqdn); fqdn != "" {
		add("mail." + fqdn)
		add("smtp." + fqdn)
	}
	return hosts
}

func defaultGatewayIPv4() string {
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/net/route")
		if err == nil {
			for _, line := range strings.Split(string(data), "\n")[1:] {
				fields := strings.Fields(line)
				if len(fields) < 4 || fields[1] != "00000000" {
					continue
				}
				flags, parseErr := strconv.ParseUint(fields[3], 16, 32)
				gateway, gatewayErr := strconv.ParseUint(fields[2], 16, 32)
				if parseErr == nil && gatewayErr == nil && flags&2 != 0 {
					return net.IPv4(byte(gateway), byte(gateway>>8), byte(gateway>>16), byte(gateway>>24)).String()
				}
			}
		}
	}
	command, args := "", []string(nil)
	switch runtime.GOOS {
	case "darwin", "freebsd", "openbsd", "netbsd", "dragonfly":
		command, args = "route", []string{"-n", "get", "default"}
	case "windows":
		command, args = "route", []string{"print", "-4", "0.0.0.0"}
	}
	if command == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, command, args...).Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		for index, field := range fields {
			if strings.EqualFold(strings.TrimSuffix(field, ":"), "gateway") && index+1 < len(fields) {
				if address := net.ParseIP(strings.Trim(fields[index+1], "()")); address != nil && address.To4() != nil {
					return address.String()
				}
			}
		}
		if runtime.GOOS == "windows" && len(fields) >= 3 && fields[0] == "0.0.0.0" && fields[1] == "0.0.0.0" {
			if address := net.ParseIP(fields[2]); address != nil && address.To4() != nil {
				return address.String()
			}
		}
	}
	return ""
}

func globalIPv4() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var addresses []netip.Addr
	shared := netip.MustParsePrefix("100.64.0.0/10")
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 || networkInterface.Flags&net.FlagLoopback != 0 {
			continue
		}
		interfaceAddresses, err := networkInterface.Addrs()
		if err != nil {
			continue
		}
		for _, interfaceAddress := range interfaceAddresses {
			prefix, err := netip.ParsePrefix(interfaceAddress.String())
			if err != nil {
				continue
			}
			address := prefix.Addr().Unmap()
			if address.Is4() && address.IsGlobalUnicast() && !address.IsPrivate() && !shared.Contains(address) {
				addresses = append(addresses, address)
			}
		}
	}
	if len(addresses) == 0 {
		return ""
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].Less(addresses[j]) })
	return addresses[0].String()
}

func deliverContactEmail(submission server.ContactSubmission) error {
	configuration := currentConfig()
	if configuration == nil {
		return fmt.Errorf("contact delivery is unavailable")
	}
	transport := activeEmailTransport()
	var role string
	switch strings.ToLower(strings.TrimSpace(submission.Type)) {
	case "privacy":
		role = "dpo"
	case "abuse", "dmca":
		role = "abuse"
	default:
		return fmt.Errorf("unsupported contact type")
	}
	to := ""
	if role == "dpo" {
		to = strings.TrimSpace(configuration.Contact.DPO.Email)
		if to == "" {
			to = configuration.Contact.ResolveContactEmail("general")
		}
	} else {
		to = configuration.Contact.ResolveContactEmail(role)
	}
	var body strings.Builder
	_, _ = consoleFprintf(&body, "Contact type: %s\nSubmitter email: %s\n", submission.Type, submission.Email)
	fieldNames := make([]string, 0, len(submission.Fields))
	for name := range submission.Fields {
		fieldNames = append(fieldNames, name)
	}
	sort.Strings(fieldNames)
	for _, name := range fieldNames {
		_, _ = consoleFprintf(&body, "\n%s:\n%s\n", name, submission.Fields[name])
	}
	webhookRole := role
	if role == "dpo" {
		webhookRole = "general"
	}
	webhookDelivered := deliverOverlayAwareWebhookSummary(configuration, webhookRole, "contact."+strings.ToLower(submission.Type),
		"Contact submission received", "A contact form submission was received.", "info", "", submission.OverlayNetwork)
	var emailErr error
	if transport != nil && to != "" {
		rendered, renderErr := renderConfiguredEmail(configuration, "contact_submission", map[string]string{
			"contact_type":    strings.ToLower(strings.TrimSpace(submission.Type)),
			"submitter_email": submission.Email, "details": body.String(),
		})
		if renderErr != nil {
			emailErr = fmt.Errorf("render contact email: %w", renderErr)
		} else {
			logTemplateWarnings(rendered.Warnings)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			emailErr = transport.Send(ctx, notification.Message{To: to, Subject: rendered.Subject, Text: rendered.Text, HTML: rendered.HTML})
			cancel()
		}
	} else if to == "" {
		emailErr = fmt.Errorf("no internal recipient is configured for the contact type")
	} else {
		emailErr = fmt.Errorf("email features require a working SMTP configuration")
	}
	if emailErr != nil && !webhookDelivered {
		return emailErr
	}
	return nil
}

func deliverSecurityReportEmail(report server.SecurityReportNotification) (bool, bool) {
	configuration := currentConfig()
	transport := activeEmailTransport()
	if configuration == nil {
		return false, false
	}
	maintainerNotified := false
	if to := configuration.Contact.ResolveContactEmail("security"); to != "" && transport != nil {
		rendered, renderErr := renderConfiguredEmail(configuration, "security_report_received", map[string]string{
			"tracking_id": report.TrackingID, "severity": report.Severity, "component": report.Component,
			"researcher_gpg":   report.ResearcherGPG,
			"encrypted_report": base64.StdEncoding.EncodeToString(report.EncryptedBody),
		})
		if renderErr != nil {
			log.Printf("WARN security report template failed tracking_id=%s", report.TrackingID)
		} else {
			logTemplateWarnings(rendered.Warnings)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			err := transport.Send(ctx, notification.Message{To: to, Subject: rendered.Subject, Text: rendered.Text, HTML: rendered.HTML})
			cancel()
			maintainerNotified = err == nil
			if err != nil {
				log.Printf("WARN encrypted security report email delivery failed tracking_id=%s", report.TrackingID)
			}
		}
	}
	webhookSummary := fmt.Sprintf("Severity: %s\nComponent: %s\nTracking ID: %s\nRead with: %s --maintenance security export %s",
		report.Severity, report.Component, report.TrackingID, ProjectName, report.TrackingID)
	webhookSeverity := "warning"
	switch strings.ToLower(report.Severity) {
	case "critical":
		webhookSeverity = "critical"
	case "low", "informational":
		webhookSeverity = "info"
	}
	deliverOverlayAwareWebhookSummary(configuration, "security", "security.report_received", "Security report received",
		webhookSummary, webhookSeverity, report.TrackingID, report.OverlayNetwork)
	researcherAcknowledged := false
	if transport != nil && strings.TrimSpace(report.ResearcherEmail) != "" && strings.TrimSpace(report.StatusURL) != "" {
		rendered, renderErr := renderConfiguredEmailWithLanguage(configuration, "security_report_ack", map[string]string{
			"tracking_id": report.TrackingID, "status_url": report.StatusURL,
		}, report.RequestLanguage)
		if renderErr == nil {
			logTemplateWarnings(rendered.Warnings)
			message, messageErr := securityReportAcknowledgmentMessage(report, rendered)
			if messageErr != nil {
				log.Printf("WARN security report acknowledgment encryption failed tracking_id=%s", report.TrackingID)
				return maintainerNotified, false
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			err := transport.Send(ctx, message)
			cancel()
			researcherAcknowledged = err == nil
		}
	}
	return maintainerNotified, researcherAcknowledged
}

func deliverOverlayAwareWebhookSummary(configuration *config.ServerConfig, role, eventType, subject, body, severity, trackingID, overlayNetwork string) bool {
	if overlayNetwork != "" {
		if configuration != nil && len(configuration.Contact.ResolveContactWebhookEndpoints(role)) > 0 {
			log.Printf("WARN notify.webhook_skipped event=%s network=%s", eventType, overlayNetwork)
		}
		return false
	}
	return deliverWebhookSummary(configuration, role, eventType, subject, body, severity, trackingID)
}

func securityReportAcknowledgmentMessage(report server.SecurityReportNotification, rendered notification.RenderedTemplate) (notification.Message, error) {
	message := notification.Message{To: report.ResearcherEmail, Subject: rendered.Subject, Text: rendered.Text, HTML: rendered.HTML}
	if strings.TrimSpace(report.ResearcherGPG) == "" {
		return message, nil
	}
	contents := []byte("Subject: " + rendered.Subject + "\n\n" + rendered.Text)
	ciphertext, err := pgp.EncryptArmored([]byte(report.ResearcherGPG), contents)
	wipeSecret(contents)
	if err != nil {
		return notification.Message{}, err
	}
	return notification.Message{To: report.ResearcherEmail, Subject: "Encrypted security report acknowledgment", Text: string(ciphertext)}, nil
}

func logTemplateWarnings(warnings []string) {
	for _, warning := range warnings {
		log.Printf("WARN %s", warning)
	}
}

func htmlEscape(value string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&#39;").Replace(value)
}
