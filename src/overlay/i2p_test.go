package overlay

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestI2PUnavailableProviderCreatesNoResources(t *testing.T) {
	root := t.TempDir()
	service, err := StartI2P(context.Background(), I2PConfig{
		Enabled: true, Binary: filepath.Join(root, "missing-i2pd"), SAMAddress: "127.0.0.1:1",
		ConfigDir: filepath.Join(root, "config"), DataDir: filepath.Join(root, "data"), LogDir: filepath.Join(root, "logs"),
		BackendHandler: http.NotFoundHandler(), BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("StartI2P() error = %v", err)
	}
	if service.Provider() != I2PProviderNone || service.BackendPort() != 0 {
		t.Fatalf("provider=%q backend port=%d; want no provider and no listener", service.Provider(), service.BackendPort())
	}
	for _, path := range []string{"config", "data", "logs"} {
		if _, err := os.Lstat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Errorf("unavailable provider created %s (stat error %v)", path, err)
		}
	}
}
