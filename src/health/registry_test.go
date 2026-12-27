package health

import (
	"reflect"
	"testing"
)

func TestRegistryPreservesOrderAndReplacesChecks(t *testing.T) {
	original := Registrations()
	t.Cleanup(func() {
		if err := Replace(original); err != nil {
			t.Errorf("restore registry: %v", err)
		}
	})
	if err := Replace(nil); err != nil {
		t.Fatal(err)
	}
	if err := Register("data_jokes", true, func() string { return "ok" }); err != nil {
		t.Fatal(err)
	}
	if err := Register("geoip_country", false, func() string { return "degraded" }); err != nil {
		t.Fatal(err)
	}
	if err := Register("data_jokes", true, func() string { return "error" }); err != nil {
		t.Fatal(err)
	}
	if got := Snapshot(); !reflect.DeepEqual(got, []HealthCheckResult{
		{Key: "data_jokes", Kind: "data", Critical: true, Status: "error"},
		{Key: "geoip_country", Kind: "geoip", Status: "degraded"},
	}) {
		t.Fatalf("registry snapshot = %#v", got)
	}
	if got := KindFor("geoip_country"); got != "geoip" {
		t.Fatalf("registered health check kind = %q, want geoip", got)
	}
}

func TestRegistryRejectsUnsafeKeysAndHandlesBrokenCallbacks(t *testing.T) {
	original := Registrations()
	t.Cleanup(func() {
		if err := Replace(original); err != nil {
			t.Errorf("restore registry: %v", err)
		}
	})
	if err := Replace(nil); err != nil {
		t.Fatal(err)
	}
	if err := Register("../database.yml", false, func() string { return "ok" }); err == nil {
		t.Fatal("accepted a path as a health key")
	}
	if err := Register("database", false, func() string { panic("private error") }); err != nil {
		t.Fatal(err)
	}
	if got := Snapshot(); len(got) != 1 || got[0].Status != "error" {
		t.Fatalf("panicking callback leaked or returned an invalid status: %#v", got)
	}
}
