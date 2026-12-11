package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/config"
)

// These tests mutate process env, so they are deliberately not parallel
// (mirroring the existing config tests). The contract under test: unset or
// empty variables keep their defaults (a stock first run is unaffected),
// while explicitly set invalid values fail startup with an error naming the
// variable instead of silently falling back to a default.

func TestLoadDefaultsWhenEnvUnsetOrEmpty(t *testing.T) {
	for _, name := range []string{
		"ALLOW_PRIVATE_OUTBOUND", "SESSION_TTL_HOURS", "LOGIN_LIMIT_PER_MINUTE",
		"DEFAULT_STORAGE_QUOTA_BYTES", "FORCE_HTTPS", "TRUSTED_PROXIES",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("BASE_URL", "https://mail.example.com")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("empty env must keep defaults, got error: %v", err)
	}
	if !cfg.AllowPrivateOutbound {
		t.Fatal("ALLOW_PRIVATE_OUTBOUND default changed")
	}
	if cfg.SessionTTL != 336*time.Hour {
		t.Fatalf("SESSION_TTL default = %v, want 336h", cfg.SessionTTL)
	}
	if cfg.LoginLimitPerMinute != 10 {
		t.Fatalf("LOGIN_LIMIT_PER_MINUTE default = %d, want 10", cfg.LoginLimitPerMinute)
	}
}

func TestLoadRejectsInvalidEnvValues(t *testing.T) {
	cases := []struct{ name, value string }{
		{"ALLOW_PRIVATE_OUTBOUND", "flase"},
		{"TRUST_PROXY_HEADERS", "maybe"},
		{"SESSION_TTL_HOURS", "abc"},
		{"SESSION_TTL_HOURS", "0"},
		{"SESSION_TTL_HOURS", "-3"},
		{"SESSION_TTL_HOURS", "999999"},
		{"LOGIN_LIMIT_PER_MINUTE", "-1"},
		{"SEND_LIMIT_PER_MINUTE", "-1"},
		{"REGISTER_LIMIT_PER_MINUTE", "-1"},
		{"MAX_MESSAGE_BYTES", "banana"},
		{"DEFAULT_STORAGE_QUOTA_BYTES", "-1"},
		{"BODY_READ_TIMEOUT_SECONDS", "-1"},
		{"WEBHOOK_RETRY_WINDOW_DAYS", "-2"},
		{"SMTP_SUBMISSION_REQUIRE_TLS", "flase"},
		// Duration overflow: each value wraps to a small positive duration
		// (e.g. 18446744074s -> ~290ms) if converted before validation, so
		// only a raw-range check rejects it.
		{"BODY_READ_TIMEOUT_SECONDS", "18446744074"},
		{"OUTBOUND_HTTP_TIMEOUT_SECONDS", "18446744074"},
		{"WEBHOOK_RETRY_WINDOW_DAYS", "213504"},
		{"MX_RECEIPT_RETENTION_HOURS", "5124096"},
		{"APPROVAL_EXPIRY_HOURS", "5124096"},
		{"OUTBOUND_CONCURRENCY", "lots"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			t.Setenv("BASE_URL", "https://mail.example.com")
			t.Setenv(tc.name, tc.value)
			_, err := config.Load()
			if err == nil {
				t.Fatalf("%s=%q accepted, want startup error", tc.name, tc.value)
			}
			if !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("error %q does not name %s", err.Error(), tc.name)
			}
		})
	}
}

func TestLoadAllowsZeroLimitsAndQuota(t *testing.T) {
	// An explicit 0 keeps its established meaning (throttling/quota/timeout
	// disabled, with a startup warning logged by cmd/server); only negative
	// or out-of-range values are errors.
	t.Setenv("BASE_URL", "https://mail.example.com")
	t.Setenv("LOGIN_LIMIT_PER_MINUTE", "0")
	t.Setenv("SEND_LIMIT_PER_MINUTE", "0")
	t.Setenv("REGISTER_LIMIT_PER_MINUTE", "0")
	t.Setenv("DEFAULT_STORAGE_QUOTA_BYTES", "0")
	t.Setenv("BODY_READ_TIMEOUT_SECONDS", "0")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("explicit zero limits must load, got: %v", err)
	}
	if cfg.LoginLimitPerMinute != 0 || cfg.DefaultQuotaBytes != 0 || cfg.BodyReadTimeout != 0 {
		t.Fatalf("zero values not carried: %+v", cfg)
	}
}

func TestSMTPSubmissionRequireTLSStrictParsing(t *testing.T) {
	// The strict boolean parser governs SMTP_SUBMISSION_REQUIRE_TLS like
	// every other boolean: valid spellings mean what they say (yes/1 enable
	// required TLS instead of silently evaluating to false), unset or empty
	// keeps the optional-TLS default, and an invalid spelling is a startup
	// error naming the variable.
	for _, v := range []string{"true", "TRUE", "1", "yes", "on"} {
		t.Run("true:"+v, func(t *testing.T) {
			t.Setenv("BASE_URL", "https://mail.example.com")
			t.Setenv("SMTP_SUBMISSION_CERT_FILE", "c.pem")
			t.Setenv("SMTP_SUBMISSION_KEY_FILE", "k.pem")
			t.Setenv("SMTP_SUBMISSION_REQUIRE_TLS", v)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("SMTP_SUBMISSION_REQUIRE_TLS=%q rejected: %v", v, err)
			}
			if !cfg.SMTPSubmissionRequireTLS {
				t.Fatalf("SMTP_SUBMISSION_REQUIRE_TLS=%q did not require TLS", v)
			}
		})
	}
	for _, v := range []string{"false", "0", "no", "off", ""} {
		t.Run("false:"+v, func(t *testing.T) {
			t.Setenv("BASE_URL", "https://mail.example.com")
			t.Setenv("SMTP_SUBMISSION_CERT_FILE", "c.pem")
			t.Setenv("SMTP_SUBMISSION_KEY_FILE", "k.pem")
			t.Setenv("SMTP_SUBMISSION_REQUIRE_TLS", v)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("SMTP_SUBMISSION_REQUIRE_TLS=%q rejected: %v", v, err)
			}
			if cfg.SMTPSubmissionRequireTLS {
				t.Fatalf("SMTP_SUBMISSION_REQUIRE_TLS=%q must keep optional TLS", v)
			}
		})
	}
	for _, v := range []string{"flase", "tru", "2"} {
		t.Run("invalid:"+v, func(t *testing.T) {
			t.Setenv("BASE_URL", "https://mail.example.com")
			t.Setenv("SMTP_SUBMISSION_CERT_FILE", "c.pem")
			t.Setenv("SMTP_SUBMISSION_KEY_FILE", "k.pem")
			t.Setenv("SMTP_SUBMISSION_REQUIRE_TLS", v)
			_, err := config.Load()
			if err == nil || !strings.Contains(err.Error(), "SMTP_SUBMISSION_REQUIRE_TLS") {
				t.Fatalf("SMTP_SUBMISSION_REQUIRE_TLS=%q err=%v, want startup error naming the variable", v, err)
			}
		})
	}
	// yes/1 really do mean "require TLS": without a certificate pair the
	// load must fail, not silently run optional TLS.
	for _, v := range []string{"yes", "1"} {
		t.Run("requires-cert:"+v, func(t *testing.T) {
			t.Setenv("BASE_URL", "https://mail.example.com")
			t.Setenv("SMTP_SUBMISSION_CERT_FILE", "")
			t.Setenv("SMTP_SUBMISSION_KEY_FILE", "")
			t.Setenv("SMTP_SUBMISSION_REQUIRE_TLS", v)
			_, err := config.Load()
			if err == nil || !strings.Contains(err.Error(), "SMTP_SUBMISSION_REQUIRE_TLS") {
				t.Fatalf("SMTP_SUBMISSION_REQUIRE_TLS=%q without cert err=%v, want startup error", v, err)
			}
		})
	}
}

func TestForceHTTPSRequiresTrustedProxies(t *testing.T) {
	t.Setenv("BASE_URL", "https://mail.example.com")
	t.Setenv("FORCE_HTTPS", "true")
	t.Setenv("TRUSTED_PROXIES", "")
	if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXIES") {
		t.Fatalf("FORCE_HTTPS without TRUSTED_PROXIES must fail naming TRUSTED_PROXIES, got: %v", err)
	}
	t.Setenv("TRUSTED_PROXIES", "127.0.0.1")
	if _, err := config.Load(); err != nil {
		t.Fatalf("FORCE_HTTPS with a trusted proxy must load, got: %v", err)
	}
}
