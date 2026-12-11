package mxagent_test

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/mxagent"
)

func TestLoadStagingDefaultsAndValidation(t *testing.T) {
	t.Setenv("MX_MAX_MESSAGE_BYTES", "")
	t.Setenv("MX_STAGING_BYTES", "")
	cfg, err := mxagent.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxStagingBytes != 256<<20 {
		t.Fatalf("staging default %d", cfg.MaxStagingBytes)
	}
	// Staging smaller than a single message is a configuration error.
	t.Setenv("MX_MAX_MESSAGE_BYTES", "10485760")
	t.Setenv("MX_STAGING_BYTES", "1048576")
	if _, err := mxagent.Load(); err == nil {
		t.Fatal("expected error when MX_STAGING_BYTES < MX_MAX_MESSAGE_BYTES")
	}
}

func TestLoadRequireTLSValidation(t *testing.T) {
	t.Setenv("MX_REQUIRE_TLS", "true")
	t.Setenv("MX_TLS_CERT", "")
	t.Setenv("MX_TLS_KEY", "")
	if _, err := mxagent.Load(); err == nil {
		t.Fatal("MX_REQUIRE_TLS without a certificate must be rejected")
	}
	t.Setenv("MX_TLS_CERT", "/tmp/cert.pem")
	t.Setenv("MX_TLS_KEY", "/tmp/key.pem")
	cfg, err := mxagent.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RequireTLS {
		t.Fatal("RequireTLS not parsed")
	}
}

func TestWatchShutdownFDCancelsOnEOF(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Put the read end on fd 3 so WatchShutdownFD wraps it, then close the
	// writer to deliver EOF, mirroring the embedded parent closing its pipe.
	if err := syscall.Dup3(int(r.Fd()), 3, 0); err != nil {
		t.Skipf("cannot place pipe on fd 3: %v", err)
	}
	r.Close()
	t.Setenv(mxagent.ShutdownFDEnv, "3")
	ctx, cancel := mxagent.WatchShutdownFD(context.Background())
	defer cancel()
	_ = w.Close()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("context not cancelled after EOF")
	}
}

func TestWatchShutdownFDNoEnv(t *testing.T) {
	t.Setenv(mxagent.ShutdownFDEnv, "")
	ctx, cancel := mxagent.WatchShutdownFD(context.Background())
	defer cancel()
	if ctx.Err() != nil {
		t.Fatal("context should be live with no fd")
	}
}

func TestLoadRejectsGarbageEnvValues(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"MX_VERIFY_SPF", "nah"},
		{"MX_READ_TIMEOUT_SECONDS", "abc"},
		{"MX_READ_TIMEOUT_SECONDS", "-1"},
		// Duration overflow: 18446744074s wraps to ~290ms when converted to
		// a time.Duration before validation, so only a raw-range check
		// rejects it.
		{"MX_READ_TIMEOUT_SECONDS", "18446744074"},
		{"MX_WRITE_TIMEOUT_SECONDS", "18446744074"},
		{"MX_DATA_TIMEOUT_SECONDS", "18446744074"},
		{"MX_DNS_TIMEOUT_SECONDS", "18446744074"},
		{"MX_MAX_RECIPIENTS", "many"},
	} {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			_, err := mxagent.Load()
			if err == nil {
				t.Fatalf("%s=%q accepted, want error", tc.name, tc.value)
			}
			if !strings.Contains(err.Error(), tc.name) && !strings.Contains(err.Error(), "timeout") {
				t.Fatalf("error %q names neither %s nor the timeout", err.Error(), tc.name)
			}
		})
	}
}

func TestWatchShutdownFDInvalid(t *testing.T) {
	t.Setenv(mxagent.ShutdownFDEnv, "not-a-number")
	ctx, cancel := mxagent.WatchShutdownFD(context.Background())
	defer cancel()
	if ctx.Err() != nil {
		t.Fatal("context should be live with an invalid fd")
	}
}
