package route

import (
	"strings"
	"testing"
)

func TestContactCaptchaCSPUsesOnlySelectedProviderHosts(t *testing.T) {
	t.Cleanup(func() { SetContactCaptchaProvider("simple") })
	for _, test := range []struct {
		provider string
		want     string
	}{
		{provider: "recaptcha", want: "www.google.com/recaptcha"},
		{provider: "hcaptcha", want: "hcaptcha.com"},
	} {
		SetContactCaptchaProvider(test.provider)
		script, connect, frame := contactCaptchaCSP("/server/contact", "jokes.example.test")
		if !strings.Contains(script, test.want) || !strings.Contains(connect, test.want) || !strings.Contains(frame, test.want) {
			t.Errorf("%s CSP = script %q, connect %q, frame %q", test.provider, script, connect, frame)
		}
		for _, host := range []string{"jokes.example.test.onion", "jokes.example.test.i2p"} {
			if script, connect, frame := contactCaptchaCSP("/server/contact", host); script != "" || connect != "" || frame != "" {
				t.Errorf("overlay host %q enabled third-party CSP: %q %q %q", host, script, connect, frame)
			}
		}
	}
	SetContactCaptchaProvider("recaptcha")
	if script, connect, frame := contactCaptchaCSP("/server/help", "jokes.example.test"); script != "" || connect != "" || frame != "" {
		t.Errorf("non-contact page enabled provider CSP: %q %q %q", script, connect, frame)
	}
}
