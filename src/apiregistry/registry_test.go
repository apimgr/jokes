package apiregistry

import (
	"net/http"
	"testing"
)

func TestRouteTimeoutClassDefaultsAndValidation(t *testing.T) {
	newRoute := func(class string) Route {
		return Route{Method: http.MethodGet, Path: "/resource", OperationID: "getResource", Summary: "Read resource", Auth: "none", Class: class}
	}

	registry := New(nil)
	if err := registry.Add(newRoute("")); err != nil {
		t.Fatalf("Add() standard route: %v", err)
	}
	routes := registry.Routes()
	if len(routes) != 1 || routes[0].Class != "standard" {
		t.Fatalf("default timeout class = %+v, want standard", routes)
	}

	for _, class := range []string{"upload", "download", "stream", "job"} {
		registry := New(nil)
		if err := registry.Add(newRoute(class)); err != nil {
			t.Errorf("Add() class %q: %v", class, err)
		}
	}
	if err := New(nil).Add(newRoute("unknown")); err == nil {
		t.Fatal("Add() accepted an unsupported timeout class")
	}
}
