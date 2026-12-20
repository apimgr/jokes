package overlay

import "testing"

func TestTorMetricsStatusUsesProcessState(t *testing.T) {
	for _, test := range []struct {
		name    string
		manager *TorManager
		want    bool
	}{
		{name: "starting process", manager: &TorManager{state: "starting", pid: 123}, want: true},
		{name: "healthy process", manager: &TorManager{state: "healthy", pid: 123}, want: true},
		{name: "unavailable process", manager: &TorManager{state: "unavailable", pid: 123}},
		{name: "stopped process", manager: &TorManager{state: "stopped"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			running, circuitEstablished := test.manager.MetricsStatus()
			if running != test.want {
				t.Errorf("running = %t, want %t", running, test.want)
			}
			if !test.want && circuitEstablished {
				t.Error("circuit is established without a running process")
			}
		})
	}
	var manager *TorManager
	if running, circuitEstablished := manager.MetricsStatus(); running || circuitEstablished {
		t.Fatalf("nil manager status = (%t, %t), want (false, false)", running, circuitEstablished)
	}
}
