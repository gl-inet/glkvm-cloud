package notification

import (
	"strings"
	"testing"
)

// A device name or a rule title is attacker-influenced; without sanitising they
// could append headers of their own to the message.
func TestBuildMIMEDoesNotAllowHeaderInjection(t *testing.T) {
	msg := string(buildMIME(
		"kvm@example.com\r\nBcc: attacker@example.com",
		[]string{"ops@example.com\nBcc: attacker@example.com"},
		"Device online\r\nContent-Type: text/plain",
		"<p>body</p>",
	))

	header, body, found := strings.Cut(msg, "\r\n\r\n")
	if !found {
		t.Fatalf("message has no header/body separator:\n%q", msg)
	}
	if strings.Contains(header, "attacker@example.com") && !strings.Contains(header, "Bcc") {
		t.Logf("address retained in a sanitised header, which is safe: %q", header)
	}
	for _, line := range strings.Split(header, "\r\n") {
		if strings.HasPrefix(line, "Bcc:") {
			t.Fatalf("injected Bcc header survived sanitising:\n%s", header)
		}
	}
	contentTypes := 0
	for _, line := range strings.Split(header, "\r\n") {
		if strings.HasPrefix(line, "Content-Type:") {
			contentTypes++
		}
	}
	if contentTypes != 1 {
		t.Fatalf("expected exactly one Content-Type header, got %d:\n%s", contentTypes, header)
	}
	if !strings.HasSuffix(body, "<p>body</p>") {
		t.Fatalf("body was altered: %q", body)
	}
}

func TestValidAddress(t *testing.T) {
	valid := []string{"ops@example.com", "first.last@sub.example.co.uk"}
	invalid := []string{
		"", "no-at-sign", "ops@example.com\r\nBcc: x@example.com",
		"ops@example.com,evil@example.com", "Name <ops@example.com>",
	}
	for _, addr := range valid {
		if !validAddress(addr) {
			t.Errorf("validAddress(%q) = false, want true", addr)
		}
	}
	for _, addr := range invalid {
		if validAddress(addr) {
			t.Errorf("validAddress(%q) = true, want false", addr)
		}
	}
}

// Values rendered into the HTML body must not be able to carry markup either.
func TestRenderNotificationEmailEscapesFields(t *testing.T) {
	out := RenderNotificationEmail("<script>alert(1)</script>", []EmailField{
		{Label: "<b>name</b>", Value: "<img src=x onerror=alert(2)>"},
	})
	for _, needle := range []string{"<script>", "<b>name</b>", "<img src=x"} {
		if strings.Contains(out, needle) {
			t.Errorf("rendered email still contains %q", needle)
		}
	}
	if !strings.Contains(out, "&lt;script&gt;") {
		t.Errorf("expected escaped title in output")
	}
}
