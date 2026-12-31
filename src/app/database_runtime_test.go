package app

import "testing"

func TestMetricsTokenAuditKeyUsesCanonicalConfigurationPath(t *testing.T) {
	tests := map[string]string{
		"prometheus": "metric.prometheus.token",
		"grafana":    "metric.grafana.token",
		"loki":       "metric.loki.status_token",
	}
	for service, want := range tests {
		t.Run(service, func(t *testing.T) {
			if got := metricsTokenAuditKey(service); got != want {
				t.Fatalf("metricsTokenAuditKey(%q) = %q, want %q", service, got, want)
			}
		})
	}
}
