package notification

import (
	"context"
	"mime"
	"net"
	"net/mail"
	"net/netip"
	"strings"
	"testing"
)

func TestBuildMessageHeadersAndMultipart(t *testing.T) {
	transport := NewSMTP(SMTPConfig{FromName: "Jokes Café", FromEmail: "no-reply@example.org", ReplyTo: "support@example.org", FQDN: "example.org"})
	wire, from, to, err := transport.buildMessage(Message{To: "user@example.net", Subject: "Résumé", Text: "Plain content", HTML: "<p>HTML content</p>"})
	if err != nil {
		t.Fatal(err)
	}
	text := string(wire)
	for _, header := range []string{"From: =?utf-8?", "To: <user@example.net>", "Subject: =?utf-8?", "Date:", "Message-ID: <", "MIME-Version: 1.0", "Auto-Submitted: auto-generated", "Reply-To: <support@example.org>", "multipart/alternative", "Content-Type: text/plain; charset=UTF-8", "Content-Type: text/html; charset=UTF-8"} {
		if !strings.Contains(strings.ToLower(text), strings.ToLower(header)) {
			t.Errorf("message missing %q header/content", header)
		}
	}
	if !strings.Contains(text, "Plain content") || !strings.Contains(text, "HTML content") {
		t.Fatalf("message bodies missing: %s", text)
	}
	message, err := mail.ReadMessage(strings.NewReader(text))
	if err != nil {
		t.Fatalf("parse generated message: %v", err)
	}
	fromHeader, err := mail.ParseAddress(message.Header.Get("From"))
	if err != nil || fromHeader.Name != "Jokes Café" {
		t.Fatalf("decoded From name = %#v, %v", fromHeader, err)
	}
	decodedSubject, err := new(mime.WordDecoder).DecodeHeader(message.Header.Get("Subject"))
	if err != nil || decodedSubject != "Résumé" {
		t.Fatalf("decoded subject = %q, %v", decodedSubject, err)
	}
	if strings.Contains(text, "\n") && strings.Contains(strings.ReplaceAll(text, "\r\n", ""), "\n") {
		t.Fatal("message contains bare LF line endings")
	}
	if from != "no-reply@example.org" || to != "user@example.net" {
		t.Fatalf("envelope = %q => %q", from, to)
	}
}

func TestBuildMessageRejectsHeaderInjectionAndEmptyText(t *testing.T) {
	transport := NewSMTP(SMTPConfig{FromEmail: "no-reply@example.org"})
	base := Message{To: "user@example.net", Subject: "test", Text: "plain", HTML: "<p>html</p>"}
	for name, mutate := range map[string]func(*Message){
		"recipient": func(m *Message) { m.To = "user@example.net\r\nBcc: victim@example.org" },
		"subject":   func(m *Message) { m.Subject = "test\nBcc: victim@example.org" },
	} {
		t.Run(name, func(t *testing.T) {
			message := base
			mutate(&message)
			if _, _, _, err := transport.buildMessage(message); err == nil {
				t.Fatal("expected header injection to be rejected")
			}
		})
	}
	transport.config.FromName = "Jokes\r\nBcc: victim@example.org"
	if _, _, _, err := transport.buildMessage(base); err == nil {
		t.Fatal("expected display-name injection to be rejected")
	}
	transport.config.FromName = ""
	base.Text = ""
	if _, _, _, err := transport.buildMessage(base); err == nil {
		t.Fatal("expected empty plain text to be rejected")
	}
}

func TestPrivateSMTPAddress(t *testing.T) {
	for _, value := range []string{"10.1.2.3", "172.16.1.2", "192.168.1.2", "127.0.0.1", "169.254.1.2", "100.64.0.1", "fc00::1", "::1", "fe80::1"} {
		ip := net.ParseIP(value)
		if ip == nil {
			t.Fatalf("bad test IP %s", value)
		}
		addr, ok := netipParse(ip.String())
		if !ok || !privateSMTPAddress(addr) {
			t.Errorf("%s should be private for SMTP TLS", value)
		}
	}
	for _, value := range []string{"8.8.8.8", "2001:4860:4860::8888"} {
		addr, ok := netipParse(value)
		if !ok || privateSMTPAddress(addr) {
			t.Errorf("%s should retain TLS verification", value)
		}
	}
	if NewSMTP(SMTPConfig{Host: "relay.internal"}).tlsConfig().InsecureSkipVerify {
		t.Fatal("hostname must retain TLS verification")
	}
}

// netipParse keeps test inputs readable without exporting an implementation helper.
func netipParse(value string) (netip.Addr, bool) {
	address, err := netip.ParseAddr(value)
	return address, err == nil
}

func TestStartTLSModeRequiresServerExtension(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("220 localhost ESMTP\r\n"))
		buffer := make([]byte, 512)
		_, _ = conn.Read(buffer)
		_, _ = conn.Write([]byte("250-localhost\r\n250 SIZE 1000000\r\n"))
	}()
	addr := listener.Addr().(*net.TCPAddr)
	transport := NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: addr.Port, TLS: "starttls"})
	if err := transport.TestConnection(context.Background()); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("TestConnection error = %v, want required STARTTLS failure", err)
	}
	<-done
}
