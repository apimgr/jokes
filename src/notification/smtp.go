// Package notification contains reusable transports for operator notifications.
package notification

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/netip"
	"net/smtp"
	"strings"
	"time"
)

// SMTPConfig describes the SMTP relay and envelope identity.
type SMTPConfig struct {
	Host      string
	Port      int
	Username  string
	Password  string
	TLS       string
	FromName  string
	FromEmail string
	ReplyTo   string
	FQDN      string
	Timeout   time.Duration
}

// Message is one recipient's notification message.
type Message struct {
	To      string
	Subject string
	Text    string
	HTML    string
}

// SMTP is a stateless transport. It opens a fresh connection for each operation.
type SMTP struct{ config SMTPConfig }

// NewSMTP creates an SMTP transport. TLS mode defaults to auto and timeout to ten seconds.
func NewSMTP(config SMTPConfig) *SMTP {
	if config.TLS == "" {
		config.TLS = "auto"
	}
	if config.Timeout <= 0 {
		config.Timeout = 10 * time.Second
	}
	return &SMTP{config: config}
}

// TestConnection performs the SMTP greeting and required TLS negotiation.
func (s *SMTP) TestConnection(ctx context.Context) error {
	client, secure, conn, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if s.config.Username != "" || s.config.Password != "" {
		if !secure {
			return errors.New("SMTP credentials require TLS")
		}
		if s.config.Username == "" || s.config.Password == "" {
			return errors.New("both SMTP username and password are required")
		}
		if err := client.Auth(smtp.PlainAuth("", s.config.Username, s.config.Password, s.config.Host)); err != nil {
			return fmt.Errorf("SMTP authentication failed: %w", err)
		}
	}
	return client.Quit()
}

// Send transmits a standards-compliant message to exactly one recipient.
func (s *SMTP) Send(ctx context.Context, message Message) error {
	wire, envelopeFrom, envelopeTo, err := s.buildMessage(message)
	if err != nil {
		return err
	}
	client, secure, conn, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if s.config.Username != "" || s.config.Password != "" {
		if !secure {
			return errors.New("SMTP credentials require TLS")
		}
		if s.config.Username == "" || s.config.Password == "" {
			return errors.New("both SMTP username and password are required")
		}
		if err := client.Auth(smtp.PlainAuth("", s.config.Username, s.config.Password, s.config.Host)); err != nil {
			return fmt.Errorf("SMTP authentication failed: %w", err)
		}
	}
	if err := client.Mail(envelopeFrom); err != nil {
		return fmt.Errorf("SMTP MAIL FROM failed: %w", err)
	}
	if err := client.Rcpt(envelopeTo); err != nil {
		return fmt.Errorf("SMTP recipient rejected: %w", err)
	}
	data, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA failed: %w", err)
	}
	if _, err = data.Write(wire); err != nil {
		_ = data.Close()
		return fmt.Errorf("write SMTP message: %w", err)
	}
	if err = data.Close(); err != nil {
		return fmt.Errorf("finish SMTP message: %w", err)
	}
	return client.Quit()
}

// connect negotiates the configured transport mode and returns whether TLS was established.
func (s *SMTP) connect(ctx context.Context) (*smtp.Client, bool, net.Conn, error) {
	cfg := s.config
	if strings.TrimSpace(cfg.Host) == "" || cfg.Port < 1 || cfg.Port > 65535 {
		return nil, false, nil, errors.New("SMTP host and valid port are required")
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.TLS))
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "starttls" && mode != "tls" && mode != "none" {
		return nil, false, nil, errors.New("invalid SMTP TLS mode")
	}
	implicit := mode == "tls" || (mode == "auto" && cfg.Port == 465)
	address := net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port))
	dialer := net.Dialer{Timeout: cfg.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, false, nil, fmt.Errorf("connect to SMTP relay: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(cfg.Timeout))
	if implicit {
		tlsConn := tls.Client(conn, s.tlsConfig())
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, false, nil, fmt.Errorf("SMTP TLS handshake failed: %w", err)
		}
		conn = tlsConn
	}
	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		_ = conn.Close()
		return nil, false, nil, fmt.Errorf("SMTP greeting failed: %w", err)
	}
	secure := implicit
	if !implicit && mode != "none" {
		startTLS, _ := client.Extension("STARTTLS")
		if mode == "starttls" && !startTLS {
			_ = client.Close()
			return nil, false, nil, errors.New("SMTP server does not offer required STARTTLS")
		}
		if startTLS {
			if err := client.StartTLS(s.tlsConfig()); err != nil {
				_ = client.Close()
				return nil, false, nil, fmt.Errorf("SMTP STARTTLS failed: %w", err)
			}
			secure = true
		} else if mode == "starttls" {
			_ = client.Close()
			return nil, false, nil, errors.New("SMTP server does not offer required STARTTLS")
		}
	}
	if !secure && (cfg.Username != "" || cfg.Password != "") {
		_ = client.Close()
		return nil, false, nil, errors.New("SMTP credentials require a TLS connection")
	}
	if secure {
		if tlsConn, ok := conn.(*tls.Conn); ok {
			_ = tlsConn.SetDeadline(time.Now().Add(cfg.Timeout))
		}
	}
	return client, secure, conn, nil
}

// tlsConfig relaxes verification only for explicitly configured private IP literals.
func (s *SMTP) tlsConfig() *tls.Config {
	cfg := &tls.Config{ServerName: s.config.Host, MinVersion: tls.VersionTLS12}
	ip, err := netip.ParseAddr(strings.Trim(s.config.Host, "[]"))
	if err == nil && privateSMTPAddress(ip) {
		cfg.InsecureSkipVerify = true
	}
	return cfg
}

func privateSMTPAddress(ip netip.Addr) bool {
	if ip.Is4In6() {
		ip = ip.Unmap()
	}
	shared := netip.MustParsePrefix("100.64.0.0/10")
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || shared.Contains(ip)
}

func (s *SMTP) buildMessage(m Message) ([]byte, string, string, error) {
	for field, value := range map[string]string{"recipient": m.To, "subject": m.Subject, "from name": s.config.FromName, "from email": s.config.FromEmail, "reply-to": s.config.ReplyTo, "FQDN": s.config.FQDN} {
		if strings.ContainsAny(value, "\r\n") {
			return nil, "", "", fmt.Errorf("SMTP %s contains a line break", field)
		}
	}
	if strings.TrimSpace(m.Subject) == "" || strings.TrimSpace(m.Text) == "" || strings.TrimSpace(m.HTML) == "" {
		return nil, "", "", errors.New("SMTP subject and both message bodies are required")
	}
	to, err := parseSingleAddress(m.To)
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid SMTP recipient: %w", err)
	}
	from, err := parseSingleAddress(s.config.FromEmail)
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid SMTP sender address: %w", err)
	}
	from.Name = s.config.FromName
	if s.config.FromName == "" {
		from.Name = ""
	}
	var reply string
	if s.config.ReplyTo != "" {
		a, err := parseSingleAddress(s.config.ReplyTo)
		if err != nil {
			return nil, "", "", fmt.Errorf("invalid SMTP reply-to address: %w", err)
		}
		reply = a.String()
	}
	boundaryBytes := make([]byte, 18)
	if _, err := rand.Read(boundaryBytes); err != nil {
		return nil, "", "", errors.New("generate message boundary")
	}
	boundary := "=_jokes_" + hex.EncodeToString(boundaryBytes)
	messageIDBytes := make([]byte, 16)
	if _, err := rand.Read(messageIDBytes); err != nil {
		return nil, "", "", errors.New("generate message ID")
	}
	domain := strings.TrimSpace(s.config.FQDN)
	if domain == "" {
		domain = "localhost"
	}
	date := time.Now().Format(time.RFC1123Z)
	encodedSubject := mime.QEncoding.Encode("UTF-8", m.Subject)
	if len(encodedSubject) > 998 || len(from.String()) > 998 || len(to.String()) > 998 || len(domain) > 253 {
		return nil, "", "", errors.New("SMTP message header exceeds RFC 5322 limits")
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@%s>\r\nMIME-Version: 1.0\r\nAuto-Submitted: auto-generated\r\nContent-Type: multipart/alternative; boundary=\"%s\"\r\n", from.String(), to.String(), encodedSubject, date, hex.EncodeToString(messageIDBytes), domain, boundary)
	if reply != "" {
		fmt.Fprintf(&out, "Reply-To: %s\r\n", reply)
	}
	out.WriteString("\r\n")
	fmt.Fprintf(&out, "--%s\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", boundary)
	if err := writeQuotedPrintable(&out, m.Text); err != nil {
		return nil, "", "", err
	}
	fmt.Fprintf(&out, "\r\n--%s\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", boundary)
	if err := writeQuotedPrintable(&out, m.HTML); err != nil {
		return nil, "", "", err
	}
	fmt.Fprintf(&out, "\r\n--%s--\r\n", boundary)
	return normalizeCRLF(out.Bytes()), from.Address, to.Address, nil
}

func parseSingleAddress(value string) (*mail.Address, error) {
	if strings.ContainsAny(value, "\r\n") {
		return nil, errors.New("address contains a line break")
	}
	parsed, err := mail.ParseAddress(value)
	if err != nil {
		return nil, err
	}
	if parsed.Address == "" || strings.ContainsAny(parsed.Address, "\r\n") {
		return nil, errors.New("invalid mailbox")
	}
	if parsed.Address != strings.TrimSpace(value) {
		return nil, errors.New("mailbox must be one addr-spec without a display name")
	}
	return parsed, nil
}

func writeQuotedPrintable(w io.Writer, value string) error {
	writer := quotedprintable.NewWriter(w)
	if _, err := io.WriteString(writer, normalizeLF(value)); err != nil {
		return err
	}
	return writer.Close()
}

func normalizeLF(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
}

func normalizeCRLF(value []byte) []byte {
	return []byte(strings.ReplaceAll(strings.ReplaceAll(string(value), "\r\n", "\n"), "\n", "\r\n"))
}
