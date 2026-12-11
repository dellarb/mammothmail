package config_test

import (
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/config"
)

const testKey = "01234567890123456789012345678901"

// TestSecureContext covers the browser secure-context rule used to gate
// passkeys: https anywhere, or http on a loopback host.
func TestSecureContext(t *testing.T) {
	t.Parallel()
	cases := []struct {
		baseURL string
		want    bool
	}{
		{"https://mail.example.com", true},
		{"https://192.168.1.50:8443", true},
		{"http://localhost:8081", true},
		{"http://127.0.0.1:8081", true},
		{"http://[::1]:8081", true},
		{"http://192.168.1.50:8081", false},
		{"http://mail.example.com", false},
		{"", false},
	}
	for _, tc := range cases {
		cfg := config.Config{BaseURL: tc.baseURL}
		if got := cfg.SecureContext(); got != tc.want {
			t.Errorf("SecureContext(%q) = %v, want %v", tc.baseURL, got, tc.want)
		}
	}
}

func TestDedicatedReceiverConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, enabled, port, url, listen string
		wantError                        bool
	}{
		{name: "defaults"},
		{name: "custom", enabled: "true", port: "9090", url: "https://receive.example.com/"},
		{name: "disabled same port", enabled: "false", port: "8081"},
		{name: "blank url enabled", enabled: "true", url: " "},
		{name: "url without listener", enabled: "false", url: "https://receive.example.com"},
		{name: "bad flag", enabled: "maybe", wantError: true},
		{name: "bad port", port: "abc", wantError: true},
		{name: "zero port", port: "0", wantError: true},
		{name: "large port", port: "65536", wantError: true},
		{name: "path url", url: "https://receive.example.com/webhook", wantError: true},
		{name: "relative url", url: "receive.example.com", wantError: true},
		{name: "wrong scheme", url: "ftp://receive.example.com", wantError: true},
		{name: "conflict", port: "8081", wantError: true},
		{name: "explicit host conflict", port: "9090", listen: "127.0.0.1:9090", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("APP_ENCRYPTION_KEY", testKey)
			t.Setenv("BASE_URL", "https://mail.example.com")
			t.Setenv("LISTEN_ADDR", tc.listen)
			t.Setenv("DEDICATED_RECEIVER_ENABLE", tc.enabled)
			t.Setenv("DEDICATED_RECEIVER_PORT", tc.port)
			t.Setenv("DEDICATED_RECEIVER_URL", tc.url)
			cfg, err := config.Load()
			if tc.wantError {
				if err == nil {
					t.Fatal("expected configuration error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DedicatedReceiverEnable != (tc.enabled != "false") {
				t.Fatalf("unexpected enable flag: %v", cfg.DedicatedReceiverEnable)
			}
			if tc.port == "" && cfg.DedicatedReceiverPort != 8082 {
				t.Fatalf("default port = %d", cfg.DedicatedReceiverPort)
			}
			wantURL := "https://mail.example.com"
			if tc.url != "" && tc.url != " " {
				wantURL = "https://receive.example.com"
			}
			if cfg.ReceiverURL() != wantURL {
				t.Fatalf("ReceiverURL = %q, want %q", cfg.ReceiverURL(), wantURL)
			}
			if cfg.WebAuthnRPID() != "mail.example.com" || cfg.WebAuthnOrigins()[0] != cfg.BaseURL {
				t.Fatal("receiver settings changed the passkey origin")
			}
		})
	}
}

func TestDefaultListeners(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("LISTEN_ADDR", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8081" {
		t.Fatalf("ListenAddr = %q, want :8081", cfg.ListenAddr)
	}
	if config.InboundAddr != ":8082" {
		t.Fatalf("config.InboundAddr = %q, want :8082", config.InboundAddr)
	}
}

func TestListenAddrMustDifferFromInbound(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("LISTEN_ADDR", config.InboundAddr)
	if _, err := config.Load(); err == nil {
		t.Fatal("expected error when LISTEN_ADDR equals the inbound listener")
	}
}

func TestAllowPrivateOutboundByDefault(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("ALLOW_PRIVATE_OUTBOUND", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequirePublicOutbound() {
		t.Fatal("self-hosted must allow private outbound by default")
	}
	t.Setenv("ALLOW_PRIVATE_OUTBOUND", "false")
	cfg, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RequirePublicOutbound() {
		t.Fatal("opting in to the public-only guard must enforce it")
	}
}

func TestRemoteSyncConcurrencyConfiguration(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("REMOTE_SYNC_CONCURRENCY", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RemoteSyncConcurrency != 2 {
		t.Fatalf("default remote sync concurrency = %d, want 2", cfg.RemoteSyncConcurrency)
	}

	t.Setenv("REMOTE_SYNC_CONCURRENCY", "4")
	cfg, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RemoteSyncConcurrency != 4 {
		t.Fatalf("configured remote sync concurrency = %d, want 4", cfg.RemoteSyncConcurrency)
	}

	t.Setenv("REMOTE_SYNC_CONCURRENCY", "0")
	if _, err := config.Load(); err == nil {
		t.Fatal("expected zero concurrency to be rejected")
	}
}

func TestHostedModeIsRejected(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("MODE", "hosted")
	if _, err := config.Load(); err == nil {
		t.Fatal("MODE=hosted must be rejected")
	}
}

func TestOutboundHTTPTimeoutAndConcurrency(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)

	// Defaults.
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OutboundHTTPTimeout != 300*time.Second {
		t.Fatalf("default OutboundHTTPTimeout = %s, want 5m", cfg.OutboundHTTPTimeout)
	}
	if cfg.OutboundConcurrency != 5 || cfg.OutboundConcurrencyCount() != 5 {
		t.Fatalf("default OutboundConcurrency = %d, want 5", cfg.OutboundConcurrency)
	}
	// The per-attempt budget must exceed the client timeout so the client fires
	// first and an ambiguous send is reported as a timeout, not a cancelled ctx.
	if cfg.OutboundDeliveryAttemptTimeout() <= cfg.OutboundHTTPTimeout {
		t.Fatalf("attempt timeout %s must exceed the client timeout %s", cfg.OutboundDeliveryAttemptTimeout(), cfg.OutboundHTTPTimeout)
	}

	// Overrides.
	t.Setenv("OUTBOUND_HTTP_TIMEOUT_SECONDS", "600")
	t.Setenv("OUTBOUND_CONCURRENCY", "8")
	cfg, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OutboundHTTPTimeout != 600*time.Second {
		t.Fatalf("OutboundHTTPTimeout = %s, want 10m", cfg.OutboundHTTPTimeout)
	}
	if cfg.OutboundConcurrency != 8 {
		t.Fatalf("OutboundConcurrency = %d, want 8", cfg.OutboundConcurrency)
	}

	// Out-of-range concurrency is refused.
	t.Setenv("OUTBOUND_CONCURRENCY", "0")
	if _, err := config.Load(); err == nil {
		t.Fatal("OUTBOUND_CONCURRENCY=0 must be rejected")
	}
	t.Setenv("OUTBOUND_CONCURRENCY", "33")
	if _, err := config.Load(); err == nil {
		t.Fatal("OUTBOUND_CONCURRENCY=33 must be rejected")
	}

	// A non-positive HTTP timeout is refused.
	t.Setenv("OUTBOUND_CONCURRENCY", "5")
	t.Setenv("OUTBOUND_HTTP_TIMEOUT_SECONDS", "0")
	if _, err := config.Load(); err == nil {
		t.Fatal("OUTBOUND_HTTP_TIMEOUT_SECONDS=0 must be rejected")
	}
}

func TestTrustedProxiesParsing(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("TRUSTED_PROXIES", "10.0.0.1,192.168.1.0/24,2001:db8::/32")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TrustedProxies) != 3 {
		t.Fatalf("got %d proxies", len(cfg.TrustedProxies))
	}
	if !cfg.IsTrustedProxy("10.0.0.1:1234") {
		t.Fatal("exact IP should be trusted")
	}
	if !cfg.IsTrustedProxy("192.168.1.55:80") {
		t.Fatal("CIDR member should be trusted")
	}
	if cfg.IsTrustedProxy("192.168.2.1:80") {
		t.Fatal("non-member should not be trusted")
	}
	if cfg.IsTrustedProxy("8.8.8.8:53") {
		t.Fatal("untrusted peer should not be trusted")
	}
}

func TestTrustedProxiesBareIPAndHostCIDR(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("TRUSTED_PROXIES", "203.0.113.10,10.2.2.0/24")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsTrustedProxy("203.0.113.10:443") {
		t.Fatal("bare IP should be treated as /32")
	}
	if cfg.IsTrustedProxy("10.1.1.19:443") {
		t.Fatal("bare IP should not match a neighbouring host")
	}
	if !cfg.IsTrustedProxy("10.2.2.7:443") {
		t.Fatal("host CIDR should match")
	}
}

func TestTrustedProxiesInvalid(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("TRUSTED_PROXIES", "not-a-cidr")
	if _, err := config.Load(); err == nil {
		t.Fatal("expected error for invalid TRUSTED_PROXIES")
	}
}

func TestTrustProxyHeadersRefused(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	t.Setenv("TRUSTED_PROXIES", "")
	t.Setenv("TRUST_PROXY_HEADERS", "true")
	if _, err := config.Load(); err == nil {
		t.Fatal("TRUST_PROXY_HEADERS=true must be refused: it trusts every caller")
	}
}

func TestTrustedProxiesCatchAllRefused(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	for _, v := range []string{"0.0.0.0/0", "::/0"} {
		t.Setenv("TRUSTED_PROXIES", v)
		if _, err := config.Load(); err == nil {
			t.Fatalf("TRUSTED_PROXIES=%s must be refused: it trusts every caller", v)
		}
	}
}

// A prefix wider than the floor is refused even though it is not /0: a /1 is
// not a proxy address in any real topology and still covers ordinary clients.
// This is the gap the retest recorded as an open item (the original guard
// checked each entry's prefix length only for == 0).
func TestTrustedProxiesTooWideRefused(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	for _, v := range []string{"0.0.0.0/1", "10.0.0.0/1", "::/1", "192.0.0.0/2"} {
		t.Setenv("TRUSTED_PROXIES", v)
		if _, err := config.Load(); err == nil {
			t.Fatalf("TRUSTED_PROXIES=%s must be refused: wider than the accepted floor", v)
		}
	}
}

// The floor must not refuse legitimate proxy entries. /8 is the narrowest
// accepted, and everything narrower (including the live deployment's bare IP)
// must keep loading.
func TestTrustedProxiesAtOrNarrowerThanFloorAccepted(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", testKey)
	// 0.0.0.0/8 == a /8 prefix; 255.0.0.0/8 is the narrowest accepted.
	t.Setenv("TRUSTED_PROXIES", "255.0.0.0/8")
	if _, err := config.Load(); err != nil {
		t.Fatalf("/8 must be accepted (it is the floor): %v", err)
	}
	t.Setenv("TRUSTED_PROXIES", "203.0.113.10")
	if _, err := config.Load(); err != nil {
		t.Fatalf("bare IP must be accepted: %v", err)
	}
	t.Setenv("TRUSTED_PROXIES", "10.0.0.0/9")
	if _, err := config.Load(); err != nil {
		t.Fatalf("/9 must be accepted: %v", err)
	}
}

func TestSMTPSubmissionConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		env                            map[string]string
		wantAddr                       string
		wantExplicit, wantErr, wantTLS bool
	}{
		{name: "default is plaintext on 587", wantAddr: ":587"},
		{name: "off disables", env: map[string]string{"SMTP_SUBMISSION_ADDR": "off"}, wantAddr: "", wantExplicit: true},
		{name: "custom addr", env: map[string]string{"SMTP_SUBMISSION_ADDR": "192.168.1.10:2587"}, wantAddr: "192.168.1.10:2587", wantExplicit: true},
		{name: "cert without key", env: map[string]string{"SMTP_SUBMISSION_CERT_FILE": "c.pem"}, wantErr: true},
		{name: "require tls without cert", env: map[string]string{"SMTP_SUBMISSION_REQUIRE_TLS": "true"}, wantErr: true},
		{name: "tls", env: map[string]string{"SMTP_SUBMISSION_CERT_FILE": "c.pem", "SMTP_SUBMISSION_KEY_FILE": "k.pem", "SMTP_SUBMISSION_REQUIRE_TLS": "true"}, wantAddr: ":587", wantTLS: true},
		{name: "bad cidr", env: map[string]string{"SMTP_SUBMISSION_PLAINTEXT_CIDRS": "nope"}, wantErr: true},
		{name: "good cidr", env: map[string]string{"SMTP_SUBMISSION_PLAINTEXT_CIDRS": "100.64.0.0/10, 10.0.0.0/8"}, wantAddr: ":587"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("APP_ENCRYPTION_KEY", testKey)
			t.Setenv("BASE_URL", "https://mail.example.com")
			for _, k := range []string{"SMTP_SUBMISSION_ADDR", "SMTP_SUBMISSION_CERT_FILE", "SMTP_SUBMISSION_KEY_FILE", "SMTP_SUBMISSION_REQUIRE_TLS", "SMTP_SUBMISSION_PLAINTEXT_CIDRS", "SMTP_SUBMISSION_HOST"} {
				t.Setenv(k, tc.env[k])
			}
			cfg, err := config.Load()
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if cfg.SMTPSubmissionAddr != tc.wantAddr || cfg.SMTPSubmissionExplicit != tc.wantExplicit || cfg.SMTPSubmissionRequireTLS != tc.wantTLS {
				t.Fatalf("got addr %q explicit %v requireTLS %v", cfg.SMTPSubmissionAddr, cfg.SMTPSubmissionExplicit, cfg.SMTPSubmissionRequireTLS)
			}
		})
	}
}
