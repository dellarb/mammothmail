package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/dellarb/mammothmail/internal/admincli"
	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/config"
	"github.com/dellarb/mammothmail/internal/cryptox"
	"github.com/dellarb/mammothmail/internal/dnsfallback"
	"github.com/dellarb/mammothmail/internal/events"
	"github.com/dellarb/mammothmail/internal/httpapp"
	"github.com/dellarb/mammothmail/internal/launcher"
	"github.com/dellarb/mammothmail/internal/logging"
	"github.com/dellarb/mammothmail/internal/privdrop"
	"github.com/dellarb/mammothmail/internal/smtpsubmission"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/telemetry"
	"github.com/dellarb/mammothmail/internal/transport/mxdial"
)

// buildVersion is stamped at build time with -ldflags. When it is empty (a plain
// `go build`), the build identity falls back to the VCS revision, then to the
// binary's own build time, so /healthz always names something an operator can
// compare with the commit they deployed.
var buildVersion = ""

// releaseVersion is the semantic release version (e.g. 0.1.0-beta.9), stamped
// with -ldflags by release builds only. Telemetry reports it when set and
// falls back to the build identity otherwise.
var releaseVersion = ""

// buildIdentity resolves the running build's identity.
func buildIdentity(configured string) string {
	if configured != "" {
		return configured
	}
	if buildVersion != "" {
		return buildVersion
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		revision := ""
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				revision = s.Value
			case "vcs.modified":
				if s.Value == "true" && revision != "" {
					revision += "-dirty"
				}
			}
		}
		if revision != "" {
			return revision
		}
		return info.Main.Version
	}
	return "unknown"
}

func main() {
	// Operator commands run in the same binary but before any server setup, so
	// they do not require a full application configuration (or an encryption
	// key) and never spawn the embedded MX edge.
	if len(os.Args) > 1 && os.Args[1] == "admin" {
		os.Exit(admincli.Run(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	log := logging.New(os.Stdout, slog.LevelInfo, logging.PrefixCore)

	cfg, err := config.Load()
	if err != nil {
		log.Error("configuration error", "error", err)
		os.Exit(2)
	}
	cfg.Build = buildIdentity(cfg.Build)
	log.Info("starting", "mode", cfg.Mode, "data_dir", cfg.DataDir, "build", cfg.Build)
	// Zero-valued limits are accepted (0 disables the throttle/timeout), but
	// make the operator-visible effect impossible to miss in the log: each of
	// these was historically silent, so a stray 0 looked like protection that
	// was not there.
	if cfg.LoginLimitPerMinute == 0 || cfg.SendLimitPerMinute == 0 || cfg.RegisterLimitPerMinute == 0 {
		log.Warn("rate limiting disabled by configuration (a limit of 0 disables throttling)", "login_per_minute", cfg.LoginLimitPerMinute, "send_per_minute", cfg.SendLimitPerMinute, "register_per_minute", cfg.RegisterLimitPerMinute)
	}
	if cfg.DefaultQuotaBytes == 0 {
		log.Warn("storage quota disabled by configuration (DEFAULT_STORAGE_QUOTA_BYTES=0 means unlimited)")
	}
	if cfg.BodyReadTimeout == 0 {
		log.Warn("HTTP body-read timeout disabled by configuration (BODY_READ_TIMEOUT_SECONDS=0)")
	}
	if cfg.WebhookRetryWindow == 0 {
		log.Warn("client webhook retries expire immediately by configuration (WEBHOOK_RETRY_WINDOW_DAYS=0)")
	}

	// Install ordered resolver failover before any network client or goroutine
	// starts, so outbound provider HTTP, SMTP, direct MX, SPF/DKIM/DMARC and
	// domain checks all recover when the host's configured DNS servers fail. A
	// nil list leaves native DNS untouched.
	net.DefaultResolver = dnsfallback.New(cfg.DNSFallbackServers)
	if len(cfg.DNSFallbackServers) > 0 {
		log.Info("DNS fallback configured", "servers", cfg.DNSFallbackServers)
	}

	runUID, runGID, err := privdrop.ResolvedIdentity()
	if err != nil {
		log.Error("invalid runtime identity", "error", err)
		os.Exit(2)
	}

	// Spawn the included receiver in standby before dropping privileges, so the
	// child runs under a separate uid that can never read /data or the
	// application key. This happens unconditionally when the process is root and
	// an edge binary is present: the child binds nothing until the persisted
	// settings activate it, so an unconfigured (or remote-only) deployment
	// pays only a dormant process. A missing binary or a non-root process is
	// not fatal: the receiver is then remote-only and the admin UI reports the
	// included shape as unavailable.
	edge, edgeErr := startStandbyEdge(cfg, runUID, runGID, log)
	if edgeErr != nil {
		log.Warn("embedded MX edge unavailable; remote receiver remains available", "error", edgeErr)
	}
	if edge != nil {
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), launcher.StopTimeout)
			defer cancel()
			if err := edge.Stop(ctx); err != nil {
				log.Warn("embedded mx edge shutdown", "error", err)
			}
		}()
	}

	// Fix up the data directory and shed root before opening the database, so
	// the SQLite files and the message tree are owned by the runtime user. When
	// the process is already non-root this is a no-op.
	dropped, runUID, runGID, err := privdrop.DropToRuntimeUser(cfg.DataDir)
	if err != nil {
		log.Error("privilege drop failed", "error", err)
		os.Exit(1)
	}
	log.Info("runtime identity", "uid", runUID, "gid", runGID, "dropped", dropped)
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		log.Error("database open failed", "error", err)
		os.Exit(1)
	}
	defer st.Close()
	hub := events.NewHub()

	// The encryption key is optional to supply: APP_ENCRYPTION_KEY wins when
	// set, otherwise a key is read from (or generated into) the data directory.
	// An operator who supplies their own key keeps it out of a /data backup; a
	// generated one always has a key to work with, so a fresh deployment is
	// usable without first running openssl.
	if cfg.AppEncryptionKey == "" {
		keyPath := filepath.Join(cfg.DataDir, cryptox.KeyFileName)
		key, generated, kerr := cryptox.LoadOrCreateKeyFile(keyPath)
		if kerr != nil {
			log.Error("encryption key unavailable", "error", kerr)
			os.Exit(2)
		}
		cfg.AppEncryptionKey = key
		if generated {
			log.Warn("generated an encryption key; back it up separately from /data, or set APP_ENCRYPTION_KEY to supply your own", "path", keyPath)
		} else {
			log.Info("using encryption key from file", "path", keyPath)
		}
	}

	svc, err := app.New(cfg, st, hub)
	if err != nil {
		log.Error("application init failed", "error", err)
		os.Exit(1)
	}
	svc.Log = log
	st.SetInboxLogger(log)
	// Opt-in QuollCall telemetry and feedback. It never blocks startup: with no
	// recorded consent it does no network, identity, proof or metric work, and a
	// configuration error only disables telemetry (see docs/TELEMETRY.md).
	svc.Telemetry = telemetry.New(telemetry.Options{
		DataDir:    cfg.DataDir,
		Version:    telemetry.ReportedVersion(releaseVersion, cfg.Build),
		Deployment: cfg.TelemetryDeployment,
		Counters:   svc.Usage,
		Gauges:     st.TelemetryGauges,
		Log:        log,
	})
	svc.Telemetry.Start()
	defer svc.Telemetry.Stop()
	dialTLS, err := mxdial.ReceiverTLS(cfg.DialMXCAFile)
	if err != nil {
		log.Error("invalid Dial MX TLS configuration", "error", err)
		os.Exit(2)
	}
	// The shared dial manager serves per-domain Dial MX domains. It keeps
	// running regardless of the installation receiver mode: a domain may route
	// to its own receiver. The installation-wide receiver is owned separately by
	// mxRuntime.
	dialManager := mxdial.New(svc.DialMXBackend(), mxdial.Config{DataDir: cfg.DataDir, MaxMessageBytes: cfg.MaxMessageBytes, MaxTransactions: cfg.InboundConcurrency, TLSConfig: dialTLS, AllowPrivateDestinations: !cfg.RequirePublicOutbound()})
	svc.DialMX = dialManager
	svc.InstallDialMXStatusObserver()
	// Tusk MX endpoints are resolved live from the repository manifest at
	// setup-save time, cached, and fall back to the embedded copy. The snapshot
	// is stored per domain, so existing setups never move.
	svc.AntlerEndpoints = mxdial.DefaultAntlerResolver()
	dialCtx, dialCancel := context.WithCancel(context.Background())
	dialDone := make(chan struct{})
	go func() {
		defer close(dialDone)
		dialManager.Run(dialCtx)
	}()
	defer dialCancel()

	// The published-record watcher is the single owner of every domain's DNS
	// verdict: the receiving TXT/MX checks for a Dial MX domain and the DKIM
	// check for a Direct MX sender that signs. It re-checks on demand (a read
	// asks for a check when the cached verdict is stale) and on a slow background
	// pass, and pushes changes over SSE, so the dashboard lights and an open
	// setup dialog stay in sync without either running a lookup on a render. The
	// background pass only needs to catch a record that changes with nobody
	// looking; anything an operator is watching arrives through a demand read. It
	// shares the dial context, so it stops with the dial manager.
	svc.DNS = app.NewDNSWatcher(svc, nil)
	dnsWatchDone := make(chan struct{})
	go func() {
		defer close(dnsWatchDone)
		svc.DNS.Run(dialCtx, 15*time.Minute)
	}()

	// Start the process-owned receiver controller: it reads the persisted
	// mx_settings row and reconciles the included child or the private dialer
	// without ever crashing the core on a receiver failure.
	mxrt := startMXRuntime(svc, edge, log)
	remoteMXrt := startRemoteMXRuntime(svc, log)
	ensureSystemAdmin(svc, log)
	// Give every existing domain a DKIM signing key once, so the Direct MX record
	// is ready the moment an operator selects the provider. New domains get one
	// at creation; this covers domains that predate the column.
	if err := svc.BackfillDomainDKIMKeys(context.Background()); err != nil {
		log.Warn("domain DKIM key backfill failed", "error", err)
	}
	worker := app.NewOutboxWorker(svc, log)
	// A send nudges the worker for an immediate delivery pass; the periodic
	// poll remains the backstop. Wire before serving so no request can enqueue
	// before the wake surface exists.
	svc.OutboxWaker = worker
	worker.Start()
	defer worker.Stop()
	// The remote (standalone IMAP) runtime: install the handoff/sender/forwarder
	// bridges once, then start the watcher that detects new arrivals in each
	// standalone inbox. The shared RemoteMailboxService is installed onto the HTTP
	// layer so a standalone inbox's reads and the watcher share one surface.
	remoteMailbox := app.NewRemoteMailboxService(svc)
	remoteMailbox.InstallRemoteBridges()
	actionWorker := app.NewActionWorker(svc, remoteMailbox)
	svc.ActionWaker = actionWorker
	actionWorker.Start()
	defer actionWorker.Stop()
	remoteWorker := app.NewRemoteWorker(svc, remoteMailbox, log)
	remoteWorker.Start()
	svc.RemoteDetection = remoteWorker
	h := httpapp.New(svc, log)
	h.SetRemoteMailbox(remoteMailbox)
	// A relayed connected-mailbox event carries a short body preview, so the
	// gateway records and displays real text instead of an empty placeholder.
	h.Relay.SetRemoteBody(remoteMailbox.ArrivalBodyPreview)

	type listener struct {
		name string
		srv  *http.Server
	}
	// origin is the public URL the listener is reached through, so the startup
	// log names the URL that actually serves this listener rather than a single
	// shared base_url that may not match a reverse proxy or receiver hostname.
	// note is a short human-facing clarifier appended to the startup line when a
	// listener's purpose is not obvious from its label alone.
	start := func(name, note, addr, origin string, handler http.Handler, tlsCert, tlsKey string) (*listener, error) {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("%s listener: %w", name, err)
		}
		if tlsCert != "" && tlsKey != "" {
			cert, cerr := tls.LoadX509KeyPair(tlsCert, tlsKey)
			if cerr != nil {
				ln.Close()
				return nil, fmt.Errorf("%s listener TLS: %w", name, cerr)
			}
			ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		}
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: cfg.BodyReadTimeout, IdleTimeout: 90 * time.Second}
		go func() {
			attrs := []any{"listener", name, "addr", ln.Addr().String(), "origin", origin}
			// The main listener never terminates TLS, so only the receiver
			// reports it (and only when actually configured).
			if tlsCert != "" && tlsKey != "" {
				attrs = append(attrs, "tls", true)
			}
			if note != "" {
				attrs = append(attrs, logging.Literal("note", note))
			}
			log.Info("listening", attrs...)
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Error("HTTP server failed", "listener", name, "error", err)
				os.Exit(1)
			}
		}()
		return &listener{name: name, srv: srv}, nil
	}

	mainListener, err := start("ui+api", "", cfg.ListenAddr, cfg.BaseURL, h.Handler(), "", "")
	if err != nil {
		log.Error("startup failed", "error", err)
		os.Exit(1)
	}
	// The inbound connector can optionally serve TLS so a remote MX edge reaches
	// it over verified TLS.
	listeners := []*listener{mainListener}
	if cfg.DedicatedReceiverEnable {
		inboundListener, err := start("receiver-only", "(Incoming mail webhooks only)", fmt.Sprintf(":%d", cfg.DedicatedReceiverPort), cfg.ReceiverURL(), h.InboundHandler(), cfg.InboundTLSCertFile, cfg.InboundTLSKeyFile)
		if err != nil {
			log.Error("startup failed", "error", err)
			os.Exit(1)
		}
		listeners = append(listeners, inboundListener)
	}

	submissionCtx, stopSubmission := context.WithCancel(context.Background())
	defer stopSubmission()
	if cfg.SMTPSubmissionAddr != "" {
		var submissionTLS *tls.Config
		if cfg.SMTPSubmissionCertFile != "" {
			pair, err := tls.LoadX509KeyPair(cfg.SMTPSubmissionCertFile, cfg.SMTPSubmissionKeyFile)
			if err != nil {
				log.Error("SMTP submission TLS setup failed", "error", err)
				os.Exit(1)
			}
			submissionTLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		}
		if ln, err := net.Listen("tcp", cfg.SMTPSubmissionAddr); err != nil {
			if cfg.SMTPSubmissionExplicit {
				log.Error("SMTP submission listener failed", "error", err)
				os.Exit(1)
			}
			log.Warn("SMTP submission disabled: default port unavailable; set SMTP_SUBMISSION_ADDR to choose another", "error", err)
			svc.Config.SMTPSubmissionAddr = ""
		} else {
			submission := smtpsubmission.New(submissionCtx, svc, submissionTLS)
			go func() {
				log.Info("SMTP submission listening", "addr", ln.Addr().String())
				if err := submission.Serve(ln); err != nil && submissionCtx.Err() == nil {
					log.Error("SMTP submission stopped", "error", err)
				}
			}()
			defer submission.Close()
		}
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	// An unexpected embedded edge exit is reported but not fatal: the core's
	// mailboxes, API and webhook ingest stay up, and the MX receiver status
	// reports the failure so the operator can act. A remote receiver is
	// unaffected. This is the "no core crash on unused child failure" contract.
	go func() {
		if ch := edgeExit(edge); ch != nil {
			<-ch
			if err := edge.ExitError(); err != nil {
				log.Error("embedded mx edge exited unexpectedly", "error", err)
			}
		}
	}()
	<-stop
	stopSubmission()
	dialCancel()
	// Stop the remote watcher first so no new remote connection is opened while
	// the rest of the process drains. It cancels each watcher's context and waits
	// for the goroutines to finish, so no connection or goroutine is leaked.
	remoteWorker.Stop()
	remoteMailbox.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, l := range listeners {
		if err := l.srv.Shutdown(ctx); err != nil {
			log.Warn("HTTP shutdown failed", "listener", l.name, "error", err)
		}
	}
	select {
	case <-dialDone:
	case <-ctx.Done():
		log.Warn("Dial MX shutdown timed out")
	}
	select {
	case <-dnsWatchDone:
	case <-ctx.Done():
		log.Warn("DNS watcher shutdown timed out")
	}
	// Stop the MX receiver and wait (bounded) for the included child to drain
	// and the private dialer to stop, before the deferred store close runs. The
	// bound is the child's stop grace plus a small margin.
	mxCtx, mxCancel := context.WithTimeout(context.Background(), launcher.StopTimeout+5*time.Second)
	defer mxCancel()
	if err := mxrt.Shutdown(mxCtx); err != nil {
		log.Warn("MX receiver shutdown timed out", "error", err)
	}
	// Stop the per-account Remote MX dialers before the store closes.
	if err := remoteMXrt.Shutdown(mxCtx); err != nil {
		log.Warn("Remote MX receiver shutdown timed out", "error", err)
	}
}

// ensureSystemAdmin reconciles the configured system administrator
// (ADMIN_EMAIL / ADMIN_PASSWORD, either of which may come from a *_FILE secret)
// with the database. The configured credentials are authoritative when present:
// they create the system administrator on first start and rotate its stored
// login (revoking its sessions) when either changes. When they are absent the
// stored system administrator is left untouched, so a deployment may drop them
// once provisioned. A half-configured pair is a startup error and never reaches
// this function. The password is never logged.
func ensureSystemAdmin(svc *app.Service, log *slog.Logger) {
	if svc.Config.AdminEmail != "" {
		u, changed, err := svc.Store.SyncSystemAdmin(context.Background(), svc.Config.AdminAccountName, svc.Config.AdminEmail, svc.Config.AdminPassword, svc.Config.DefaultQuotaBytes)
		if err != nil {
			log.Error("cannot configure system administrator", "error", err)
			os.Exit(1)
		}
		if changed {
			log.Info("system administrator configured", "email", u.Email, "updated", true)
		}
		return
	}
	has, err := svc.Store.HasSystemAdmin(context.Background())
	if err != nil {
		log.Error("cannot determine system administrator state", "error", err)
		os.Exit(1)
	}
	if !has {
		log.Info("Mammoth Mail has not been configured; complete the first-run setup page, or set ADMIN_EMAIL and ADMIN_PASSWORD and restart")
	}
}

// edgeExit returns the edge's exit channel, or a nil channel (blocks forever)
// when no embedded edge is running, so the select only wakes for signals.
func edgeExit(edge *launcher.Edge) <-chan struct{} {
	if edge == nil {
		return nil
	}
	return edge.Wait()
}

// startStandbyEdge spawns the included receiver as a standby child under a
// separate uid, before the core drops privileges. The child binds no listeners
// and holds no credential until the persisted settings activate it over the
// private control channel, so no MX_ENABLE value or bootstrap secret is needed
// to start it: an unconfigured deployment simply leaves it dormant. It returns
// an error (and a nil edge) when the process is not root or the child cannot be
// isolated; that is not fatal because remote mode remains available.
func startStandbyEdge(cfg config.Config, runUID, runGID int, log *slog.Logger) (*launcher.Edge, error) {
	if os.Getuid() != 0 {
		return nil, fmt.Errorf("the container must start as root so the embedded edge can run under a separate uid; " +
			"remove a strict `user:`/`cap_drop: [ALL]` from the service, or use remote mode with the mammothmail-remote-mx container (see README.md)")
	}
	if cfg.MXUID == runUID || cfg.MXGID == runGID {
		return nil, fmt.Errorf("MX_UID/MX_GID must differ from the app runtime uid/gid (%d:%d) for the edge isolation to be meaningful", runUID, runGID)
	}
	spec := launcher.Spec{
		Binary: launcher.ResolveBinary(),
		UID:    cfg.MXUID,
		GID:    cfg.MXGID,
		Env:    launcher.StandbyEnv(3, 4),
	}
	return launcher.StartStandby(context.Background(), spec, log)
}
