package app

import "testing"

func TestMetricsTokenAuditKeyUsesCanonicalConfigurationPath(t *testing.T) {
	tests := map[string]string{
		"prometheus": "metrics.prometheus.token",
		"grafana":    "metrics.grafana.token",
		"loki":       "metrics.loki.token.pull",
	}
	for service, want := range tests {
		t.Run(service, func(t *testing.T) {
			if got := metricsTokenAuditKey(service); got != want {
				t.Fatalf("metricsTokenAuditKey(%q) = %q, want %q", service, got, want)
			}
		})
	}
}
