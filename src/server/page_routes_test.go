package server

import "testing"

func TestIsCacheSafePageRequest(t *testing.T) {
	tests := []struct {
		method string
		path   string
		want   bool
	}{
		{method: "GET", path: "/", want: false},
		{method: "HEAD", path: "/jokes/11111111-1111-4111-8111-111111111111", want: false},
		{method: "GET", path: "/server/security/thanks", want: false},
		{method: "GET", path: "/server/security", want: false},
		{method: "GET", path: "/server/contact", want: false},
		{method: "GET", path: "/server/healthz", want: false},
		{method: "GET", path: "/server/security/report/sec_0123456789abcdef", want: false},
		{method: "POST", path: "/server/security/thanks", want: false},
		{method: "GET", path: "/server/unknown", want: false},
	}
	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			if got := IsCacheSafePageRequest(test.method, test.path); got != test.want {
				t.Fatalf("IsCacheSafePageRequest() = %t, want %t", got, test.want)
			}
		})
	}
}
