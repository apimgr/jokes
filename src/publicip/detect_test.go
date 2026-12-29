package publicip

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestLookupEndpointsUsesFirstSuccessfulBareAddress(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls = append(calls, request.URL.Path)
		switch request.URL.Path {
		case "/refused":
			writer.WriteHeader(http.StatusForbidden)
		case "/not-an-address":
			_, _ = writer.Write([]byte("198.51.100.1 extra"))
		case "/valid":
			_, _ = writer.Write([]byte("198.51.100.9\n"))
		}
	}))
	defer server.Close()

	got := lookupEndpoints(context.Background(), "tcp4", []string{
		server.URL + "/refused", server.URL + "/not-an-address", server.URL + "/valid", server.URL + "/unused",
	}, server.Client())
	if got != "198.51.100.9" {
		t.Fatalf("lookup address = %q, want 198.51.100.9", got)
	}
	if want := []string{"/refused", "/not-an-address", "/valid"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("lookup order = %v, want %v", calls, want)
	}
}

func TestValidPublicAddressRequiresGlobalUnicastAndRequestedFamily(t *testing.T) {
	for _, test := range []struct {
		name    string
		address string
		family  string
		want    string
	}{
		{name: "public IPv4", address: "198.51.100.7", family: "tcp4", want: "198.51.100.7"},
		{name: "public IPv6", address: "2001:db8::7", family: "tcp6", want: "2001:db8::7"},
		{name: "private IPv4", address: "10.0.0.7", family: "tcp4"},
		{name: "loopback", address: "127.0.0.1", family: "tcp4"},
		{name: "wrong family", address: "198.51.100.7", family: "tcp6"},
		{name: "scoped IPv6", address: "fe80::1", family: "tcp6"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := validPublicAddress(test.address, test.family); got != test.want {
				t.Fatalf("validPublicAddress() = %q, want %q", got, test.want)
			}
		})
	}
}
