package backup

import (
	"testing"
)

func TestVolumeCapacityAndAvailable(t *testing.T) {
	directory := t.TempDir()
	capacity, err := VolumeCapacity(directory)
	if err != nil || capacity <= 0 {
		t.Fatalf("VolumeCapacity(%q) = %d, %v", directory, capacity, err)
	}
	available, err := VolumeAvailable(directory)
	if err != nil || available < 0 || available > capacity {
		t.Fatalf("VolumeAvailable(%q) = %d, %v (capacity %d)", directory, available, err, capacity)
	}
	for _, path := range []string{"", directory + "/missing"} {
		if _, err := VolumeCapacity(path); err == nil {
			t.Errorf("VolumeCapacity(%q) succeeded for an unavailable path", path)
		}
		if _, err := VolumeAvailable(path); err == nil {
			t.Errorf("VolumeAvailable(%q) succeeded for an unavailable path", path)
		}
	}
}
