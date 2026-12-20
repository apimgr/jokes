package outbound

import (
	"net/http"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestClientRoutesThroughConfiguredTorTransport(t *testing.T) {
	t.Cleanup(func() { SetTorRoute(false, nil) })
	baseUsed := false
	torUsed := false
	baseTransport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		baseUsed = true
		return nil, nil
	})
	torTransport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		torUsed = true
		return nil, nil
	})
	base := &http.Client{Transport: baseTransport}
	tor := &http.Client{Transport: torTransport}
	SetTorRoute(true, func() *http.Client { return tor })

	routed, err := Client(base)
	if err != nil {
		t.Fatalf("Client() error = %v", err)
	}
	if routed == base {
		t.Fatal("Client() did not copy the base client")
	}
	if _, err := routed.Transport.RoundTrip(&http.Request{}); err != nil || !torUsed || baseUsed {
		t.Fatal("Client() did not copy the client and use the Tor transport")
	}
}

func TestClientFailsClosedWhenTorTransportIsUnavailable(t *testing.T) {
	t.Cleanup(func() { SetTorRoute(false, nil) })
	SetTorRoute(true, func() *http.Client { return nil })
	if routed, err := Client(&http.Client{}); err == nil || routed != nil {
		t.Fatalf("Client() = %v, %v; want unavailable error", routed, err)
	}
}

func TestClientUsesBaseWhenTorIsDisabled(t *testing.T) {
	t.Cleanup(func() { SetTorRoute(false, nil) })
	base := &http.Client{}
	SetTorRoute(false, nil)
	routed, err := Client(base)
	if err != nil || routed != base {
		t.Fatalf("Client() = %v, %v; want unchanged base client", routed, err)
	}
}
