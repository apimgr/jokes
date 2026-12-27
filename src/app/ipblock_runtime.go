package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/ipblock"
)

func newIPBlockManager(persistence ipblock.Persistence, configuration *config.ServerConfig) *ipblock.Manager {
	manager := ipblock.NewManager(persistence)
	configureIPBlockManager(manager, configuration)
	manager.SetCallbacks(recordIPBlock, recordIPUnblock, func(event ipblock.FloodEvent) {
		settings := ipblockSettings(currentConfig())
		details := map[string]any{
			"ip": event.IP, "class": event.Class, "count": event.Count, "threshold": event.Threshold,
		}
		if settings.AutoAlert {
			body := fmt.Sprintf("Request flood from %s exceeded the %s request threshold (%d of %d).", event.IP, event.Class, event.Count, event.Threshold)
			notifyOperatorEventWithDetails("abuse.request_flood", "Request flood detected", body, "warning", details)
			return
		}
		recordAuditEvent("abuse.request_flood", "security", "warn", "failure", details)
	})
	return manager
}

func configureIPBlockManager(manager *ipblock.Manager, configuration *config.ServerConfig) {
	if manager == nil || configuration == nil {
		return
	}
	security := configuration.Server.Security
	allowlist := make([]ipblock.Entry, 0, len(security.Allowlist))
	for _, entry := range security.Allowlist {
		allowlist = append(allowlist, ipblock.Entry{CIDR: entry.CIDR, Description: entry.Description})
	}
	blocked := make([]ipblock.Entry, 0, len(security.BlockedIPs))
	for _, entry := range security.BlockedIPs {
		description := strings.TrimSpace(entry.Description)
		if description == "" {
			description = strings.TrimSpace(entry.Reason)
		}
		blocked = append(blocked, ipblock.Entry{CIDR: entry.CIDR, Description: description})
	}
	settings := ipblockSettings(configuration)
	manager.Configure(allowlist, blocked, ipblock.FloodSettings{
		AutoBlock: settings.AutoBlock, AutoAlert: settings.AutoAlert,
		Multiplier: settings.Multiplier, Window: settings.Window, BlockDuration: settings.BlockDuration,
	})
}

type ipblockRuntimeSettings struct {
	AutoBlock     bool
	AutoAlert     bool
	Multiplier    int
	Window        time.Duration
	BlockDuration time.Duration
}

func ipblockSettings(configuration *config.ServerConfig) ipblockRuntimeSettings {
	settings := ipblockRuntimeSettings{AutoBlock: true, AutoAlert: true, Multiplier: 10, Window: time.Minute, BlockDuration: time.Hour}
	if configuration == nil {
		return settings
	}
	security := configuration.Server.Security
	abuse := security.AbuseDetection
	if abuse.AutoBlockIP != nil {
		settings.AutoBlock = *abuse.AutoBlockIP
	}
	if abuse.AutoAlert != nil {
		settings.AutoAlert = *abuse.AutoAlert
	}
	if abuse.RequestFlood.Multiplier > 0 {
		settings.Multiplier = abuse.RequestFlood.Multiplier
	}
	if parsed, err := time.ParseDuration(abuse.RequestFlood.Window); err == nil && parsed > 0 {
		settings.Window = parsed
	}
	if parsed, err := time.ParseDuration(abuse.RequestFlood.BlockDuration); err == nil && parsed > 0 {
		settings.BlockDuration = parsed
	}
	return settings
}

func recordIPBlock(block ipblock.Block) {
	duration := "permanent"
	if block.ExpiresAt != nil {
		duration = block.ExpiresAt.Sub(block.BlockedAt).String()
	}
	recordAuditEvent("security.ip_blocked", "security", "warn", "failure", map[string]any{
		"ip": block.IP, "reason": block.Reason, "duration": duration,
	})
}

func recordIPUnblock(block ipblock.Block) {
	recordAuditEvent("security.ip_unblocked", "security", "info", "success", map[string]any{
		"ip": block.IP, "reason": block.Reason,
	})
}

func cleanupIPBlocks(ctx context.Context, manager *ipblock.Manager) error {
	if manager == nil {
		return nil
	}
	_, err := manager.Cleanup(ctx, time.Now().UTC())
	return err
}
