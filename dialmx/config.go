package dialmx

import (
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dellarb/mammothmail/dialmx/receiver"
	"github.com/dellarb/mammothmail/internal/mxagent"
)

// Config is the standalone Dial MX receiver configuration. The HTTPS/2 session
// listener is the receiver's own; the SMTP edge, verification toggles and DNS
// resolver reuse the operator's existing MX_* environment via mxagent.Config.
// Delivery hands SMTP transactions straight to the in-process receiver.
type Config struct {
	ListenAddr, TLSCertFile, TLSKeyFile string
	SMTP                                mxagent.Config
	Receiver                            receiver.Config
}

// maxDurationSeconds is the largest whole-seconds value that converts to a
// time.Duration without overflowing an int64. Timeout env integers are
// validated against it on the raw value, before conversion: a wrapped
// product can land on a small positive duration that passes the <= 0 (and,
// for the revalidation interval, the 4-minute ceiling) checks applied to
// the converted values in validate().
const maxDurationSeconds = math.MaxInt64 / int64(time.Second)

func Load() (Config, error) {
	// Strict parsing, as in internal/config: unset/empty keeps the default;
	// an explicitly invalid value is an error naming the variable.
	ev := envReader{}
	c := Config{
		ListenAddr:  env("DIALMX_LISTEN_ADDR", ":8443"),
		TLSCertFile: strings.TrimSpace(os.Getenv("DIALMX_TLS_CERT")),
		TLSKeyFile:  strings.TrimSpace(os.Getenv("DIALMX_TLS_KEY")),
	}
	c.Receiver.Mode = env("DIALMX_MODE", "single")
	c.Receiver.CoreKey = strings.TrimSpace(os.Getenv("DIALMX_CORE_KEY"))
	c.Receiver.BrowserRedirectURL = strings.TrimSpace(os.Getenv("DIALMX_BROWSER_REDIRECT_URL"))
	c.Receiver.RequireTLS = ev.boolValue("DIALMX_REQUIRE_TLS", false)
	trusted, err := parseTrustedProxies(os.Getenv("DIALMX_TRUSTED_PROXIES"))
	if err != nil {
		return Config{}, err
	}
	c.Receiver.TrustedProxies = trusted
	readTimeoutSeconds := ev.intValue("MX_READ_TIMEOUT_SECONDS", 60)
	writeTimeoutSeconds := ev.intValue("MX_WRITE_TIMEOUT_SECONDS", 60)
	dataTimeoutSeconds := ev.intValue("MX_DATA_TIMEOUT_SECONDS", 300)
	dnsTimeoutSeconds := ev.intValue("MX_DNS_TIMEOUT_SECONDS", 10)
	// The SMTP edge keeps the documented MX_* environment.
	c.SMTP = mxagent.Config{
		Hostname:        env("MX_HOSTNAME", "localhost"),
		ListenAddr:      env("MX_LISTEN_ADDR", ":2525"),
		HealthAddr:      env("MX_HEALTH_ADDR", ""),
		TLSCertFile:     strings.TrimSpace(os.Getenv("MX_TLS_CERT")),
		TLSKeyFile:      strings.TrimSpace(os.Getenv("MX_TLS_KEY")),
		RequireTLS:      ev.boolValue("MX_REQUIRE_TLS", false),
		VerifySPF:       ev.boolValue("MX_VERIFY_SPF", true),
		VerifyDKIM:      ev.boolValue("MX_VERIFY_DKIM", true),
		VerifyDMARC:     ev.boolValue("MX_VERIFY_DMARC", true),
		DNSResolver:     strings.TrimSpace(os.Getenv("MX_DNS_RESOLVER")),
		MaxMessageBytes: ev.int64Value("MX_MAX_MESSAGE_BYTES", 30<<20),
		MaxStagingBytes: ev.int64Value("MX_STAGING_BYTES", 256<<20),
		MaxRecipients:   ev.intValue("MX_MAX_RECIPIENTS", 100),
		MaxConnections:  ev.intValue("MX_MAX_CONNECTIONS", 256),
	}
	r := &c.Receiver
	r.MaxDomainsPerConnection = ev.intValue("MX_MAX_DOMAINS_PER_CONNECTION", 128)
	r.MaxTransactionsPerConnection = ev.intValue("MX_MAX_TRANSACTIONS_PER_CONNECTION", 16)
	r.MaxTransactions = ev.intValue("MX_MAX_TRANSACTIONS", 128)
	r.MaxTransactionsPerDomain = ev.intValue("MX_MAX_TRANSACTIONS_PER_DOMAIN", 8)
	r.MaxConnsPerIP = ev.intValue("MX_PER_IP_CONN_LIMIT", 16)
	r.ConnWindowMax = ev.intValue("MX_PER_IP_CONN_WINDOW_MAX", 128)
	r.MaxAuthConcurrent = ev.intValue("MX_PER_IP_AUTH_CONCURRENT", 16)
	r.AuthWindowMax = ev.intValue("MX_PER_IP_AUTH_WINDOW_MAX", 256)
	authTimeoutSeconds := ev.intValue("MX_AUTH_TIMEOUT_SECONDS", 10)
	resolveTimeoutSeconds := ev.intValue("MX_RESOLVE_TIMEOUT_SECONDS", 10)
	ingestTimeoutSeconds := ev.intValue("MX_INGEST_TIMEOUT_SECONDS", 180)
	revalidateSeconds := ev.intValue("MX_REVALIDATE_SECONDS", 240)
	// The INFO heartbeat. 0 (or unset) selects the receiver's own default of
	// five minutes; a negative value disables it, which is useful when the log
	// is being consumed by a test harness that asserts an exact record set.
	summarySeconds := ev.intValue("DIALMX_SUMMARY_SECONDS", 300)
	if ev.err != nil {
		return Config{}, ev.err
	}
	// Validate the raw timeout seconds before converting them to durations
	// below, so an overflowing product can never wrap past these checks.
	if readTimeoutSeconds < 1 || int64(readTimeoutSeconds) > maxDurationSeconds {
		return Config{}, fmt.Errorf("MX_READ_TIMEOUT_SECONDS must be positive and must not overflow a duration")
	}
	if writeTimeoutSeconds < 1 || int64(writeTimeoutSeconds) > maxDurationSeconds {
		return Config{}, fmt.Errorf("MX_WRITE_TIMEOUT_SECONDS must be positive and must not overflow a duration")
	}
	if dataTimeoutSeconds < 1 || int64(dataTimeoutSeconds) > maxDurationSeconds {
		return Config{}, fmt.Errorf("MX_DATA_TIMEOUT_SECONDS must be positive and must not overflow a duration")
	}
	if dnsTimeoutSeconds < 1 || int64(dnsTimeoutSeconds) > maxDurationSeconds {
		return Config{}, fmt.Errorf("MX_DNS_TIMEOUT_SECONDS must be positive and must not overflow a duration")
	}
	if authTimeoutSeconds < 1 || int64(authTimeoutSeconds) > maxDurationSeconds {
		return Config{}, fmt.Errorf("MX_AUTH_TIMEOUT_SECONDS must be positive and must not overflow a duration")
	}
	if resolveTimeoutSeconds < 1 || int64(resolveTimeoutSeconds) > maxDurationSeconds {
		return Config{}, fmt.Errorf("MX_RESOLVE_TIMEOUT_SECONDS must be positive and must not overflow a duration")
	}
	if ingestTimeoutSeconds < 1 || int64(ingestTimeoutSeconds) > maxDurationSeconds {
		return Config{}, fmt.Errorf("MX_INGEST_TIMEOUT_SECONDS must be positive and must not overflow a duration")
	}
	if revalidateSeconds < 1 || revalidateSeconds > 240 {
		return Config{}, fmt.Errorf("MX_REVALIDATE_SECONDS must be positive and at most 240")
	}
	if int64(summarySeconds) > maxDurationSeconds || int64(summarySeconds) < -maxDurationSeconds {
		return Config{}, fmt.Errorf("DIALMX_SUMMARY_SECONDS is too large")
	}
	c.SMTP.ReadTimeout = time.Duration(readTimeoutSeconds) * time.Second
	c.SMTP.WriteTimeout = time.Duration(writeTimeoutSeconds) * time.Second
	c.SMTP.DataTimeout = time.Duration(dataTimeoutSeconds) * time.Second
	c.SMTP.DNSTimeout = time.Duration(dnsTimeoutSeconds) * time.Second
	r.AuthTimeout = time.Duration(authTimeoutSeconds) * time.Second
	r.ResolveTimeout = time.Duration(resolveTimeoutSeconds) * time.Second
	r.IngestTimeout = time.Duration(ingestTimeoutSeconds) * time.Second
	r.RevalidateInterval = time.Duration(revalidateSeconds) * time.Second
	r.SummaryInterval = time.Duration(summarySeconds) * time.Second
	r.SMTP = c.SMTP
	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// validate enforces the operator surface strictly. Every bound must be present
// and positive, the staging budget must admit one oversize-detecting
// reservation (MaxStagingBytes >= MaxMessageBytes+1, matching mxagent's own
// floor), the message cap must be at least 1 MiB, and the listener certificate
// pair must be set together.
func (c *Config) validate() error {
	if c.Receiver.Mode != "single" && c.Receiver.Mode != "shared" {
		return fmt.Errorf("DIALMX_MODE must be single or shared")
	}
	if c.Receiver.Mode == "single" && c.Receiver.CoreKey == "" {
		return fmt.Errorf("DIALMX_CORE_KEY is required in single mode")
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return fmt.Errorf("DIALMX_TLS_CERT and DIALMX_TLS_KEY must be set together")
	}
	// Shared mode may serve cleartext only from a trusted local proxy (the
	// proxy terminates TLS). Without an allowlist it keeps the strict
	// requirement, so a misconfiguration cannot silently expose the listener.
	// Single mode allows cleartext by default; DIALMX_REQUIRE_TLS=true applies
	// the same peer gate there.
	if c.Receiver.Mode == "shared" && c.TLSCertFile == "" && len(c.Receiver.TrustedProxies) == 0 {
		return fmt.Errorf("shared mode requires DIALMX_TLS_CERT and DIALMX_TLS_KEY, or DIALMX_TRUSTED_PROXIES for a TLS-terminating proxy")
	}
	if c.Receiver.BrowserRedirectURL != "" && !validRedirectURL(c.Receiver.BrowserRedirectURL) {
		return fmt.Errorf("DIALMX_BROWSER_REDIRECT_URL must be an https URL")
	}
	s := c.SMTP
	if s.MaxMessageBytes < 1<<20 {
		return fmt.Errorf("MX_MAX_MESSAGE_BYTES is too small")
	}
	if s.MaxStagingBytes < s.MaxMessageBytes+1 {
		return fmt.Errorf("MX_STAGING_BYTES must be at least MX_MAX_MESSAGE_BYTES+1")
	}
	if s.MaxRecipients < 1 || s.MaxConnections < 1 {
		return fmt.Errorf("MX_MAX_RECIPIENTS and MX_MAX_CONNECTIONS must be at least 1")
	}
	if s.ReadTimeout <= 0 || s.WriteTimeout <= 0 || s.DataTimeout <= 0 || s.DNSTimeout <= 0 {
		return fmt.Errorf("MX timeouts must be positive")
	}
	if (s.TLSCertFile == "") != (s.TLSKeyFile == "") {
		return fmt.Errorf("MX_TLS_CERT and MX_TLS_KEY must be set together")
	}
	if s.RequireTLS && s.TLSCertFile == "" {
		return fmt.Errorf("MX_REQUIRE_TLS needs MX_TLS_CERT and MX_TLS_KEY")
	}
	r := c.Receiver
	if r.MaxDomainsPerConnection < 1 || r.MaxTransactions < 1 || r.MaxTransactionsPerConnection < 1 || r.MaxTransactionsPerDomain < 1 {
		return fmt.Errorf("MX domain and transaction limits must be at least 1")
	}
	if r.MaxConnsPerIP < 1 || r.ConnWindowMax < 1 || r.MaxAuthConcurrent < 1 || r.AuthWindowMax < 1 {
		return fmt.Errorf("MX per-source connection and auth limits must be at least 1")
	}
	if r.MaxTransactionsPerConnection > s.MaxConnections {
		return fmt.Errorf("MX_MAX_TRANSACTIONS_PER_CONNECTION exceeds MX_MAX_CONNECTIONS")
	}
	if r.AuthTimeout <= 0 || r.ResolveTimeout <= 0 || r.IngestTimeout <= 0 || r.RevalidateInterval <= 0 || r.RevalidateInterval > 4*time.Minute {
		return fmt.Errorf("MX receiver timeouts must be positive")
	}
	return nil
}

func env(k, d string) string {
	if s := strings.TrimSpace(os.Getenv(k)); s != "" {
		return s
	}
	return d
}

// validRedirectURL bounds the browser landing redirect: an absolute https URL
// with no fragment, so a mistyped value cannot become a header injection or a
// loop back to the receiver.
func validRedirectURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Fragment != "" {
		return false
	}
	return true
}

// envReader parses typed environment values strictly (see internal/config):
// unset/empty keeps the fallback; explicitly invalid records an error naming
// the variable. An explicit negative integer still parses (the summary
// heartbeat uses -1 to disable); validity ranges stay in validate().
type envReader struct{ err error }

func (r *envReader) boolValue(name string, fallback bool) bool {
	if r.err != nil {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "":
		return fallback
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	r.err = fmt.Errorf("%s must be a boolean (1/0, true/false, yes/no, on/off), got %q", name, strings.TrimSpace(os.Getenv(name)))
	return fallback
}

func (r *envReader) intValue(name string, fallback int) int {
	if r.err != nil {
		return fallback
	}
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	n, e := strconv.Atoi(raw)
	if e != nil {
		r.err = fmt.Errorf("%s must be an integer, got %q", name, raw)
		return fallback
	}
	return n
}

func (r *envReader) int64Value(name string, fallback int64) int64 {
	if r.err != nil {
		return fallback
	}
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	n, e := strconv.ParseInt(raw, 10, 64)
	if e != nil {
		r.err = fmt.Errorf("%s must be an integer, got %q", name, raw)
		return fallback
	}
	return n
}

// minTrustedProxyBits is the narrowest prefix accepted for
// DIALMX_TRUSTED_PROXIES. Anything wider is not a proxy address in any real
// topology and would trust ordinary clients with a cleartext session. The same
// floor is enforced for the core's TRUSTED_PROXIES.
const minTrustedProxyBits = 8

// parseTrustedProxies parses a comma-separated list of IPs or CIDR networks
// into prefixes. A bare IP is a /32 or /128. An entry wider than
// minTrustedProxyBits is refused, so a typo cannot trust an entire address
// family.
func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			addr, aerr := netip.ParseAddr(part)
			if aerr != nil {
				return nil, fmt.Errorf("invalid DIALMX_TRUSTED_PROXIES entry %q: %w", part, err)
			}
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		if p.Bits() < minTrustedProxyBits {
			return nil, fmt.Errorf("DIALMX_TRUSTED_PROXIES entry %q is wider than /%d and would trust ordinary clients", part, minTrustedProxyBits)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
