package app

import (
	"reflect"
	"testing"
)

func TestConfiguredTLSDomainsIncludesCommaSeparatedDomainsAndResolvedHost(t *testing.T) {
	got := configuredTLSDomains("api.example.com", " example.com, www.example.com,API.EXAMPLE.COM,, ")
	want := []string{"example.com", "www.example.com", "api.example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("configuredTLSDomains() = %#v, want %#v", got, want)
	}
}

func TestConfiguredTLSDomainsUsesResolvedHostWhenEnvironmentEmpty(t *testing.T) {
	got := configuredTLSDomains("jokes.example", " ")
	want := []string{"jokes.example"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("configuredTLSDomains() = %#v, want %#v", got, want)
	}
}
