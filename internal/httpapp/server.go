package httpapp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/auth"
	"github.com/dellarb/mammothmail/internal/config"
	"github.com/dellarb/mammothmail/internal/hermesrelay"
	"github.com/dellarb/mammothmail/internal/limits"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/safepath"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/timezone"
)

//go:embed assets/app.js
var appJS []byte

//go:embed assets/app.css
var appCSS []byte

//go:embed assets/cloudflare-worker.js
var cloudflareWorkerTemplate []byte

//go:embed assets/logo-horizontal.png
var logoHorizontalPNG []byte

//go:embed assets/hermes-connector.png
var hermesConnectorPNG []byte

//go:embed assets/openclaw-connector.png
var openClawConnectorPNG []byte

//go:embed assets/favicon.ico
var faviconICO []byte

//go:embed assets/favicon-16x16.png
var favicon16PNG []byte

//go:embed assets/favicon-32x32.png
var favicon32PNG []byte

//go:embed assets/apple-touch-icon.png
var appleTouchIconPNG []byte

//go:embed assets/mammothmail.py
var pythonClient []byte

//go:embed assets/mammothmail.sh
var bashClient []byte

//go:embed assets/curl-cookbook.txt
var curlCookbook []byte

// The Tusk MX mail-flow diagram shown in the receiving wizard. The asset is
// identical to assets/tusk-mx-diagram.svg in the docs.
//
//go:embed assets/tusk-mx-diagram.svg
var tuskMXDiagramSVG []byte

type Server struct {
	Service         *app.Service
	Relay           *hermesrelay.Server
	Log             *slog.Logger
	loginLimiter    *limiter
	keyLoginLimiter *limiter
	// accountLoginLimiter throttles password login per account, so a caller
	// rotating source addresses (an IPv6 /64, or a trusted XFF it can vary)
	// cannot spray attempts at one account behind the per-IP limiter.
	accountLoginLimiter *limiter
	passwordLimiter     *limiter
	registerLimiter     *limiter
	// setupLimiter bounds first-run setup claim attempts per source address,
	// separate from the registration limiter so neither can exhaust the other.
	setupLimiter *limiter
	flashes      *flashStore
	assetVersion string
	// csrfSignKey signs the pre-auth double-submit CSRF token so a sibling
	// subdomain (same-site, so SameSite=Lax does not help) cannot plant a
	// known cookie value and pair it with a forged form field. The key is
	// process-local: a restart invalidates outstanding pre-auth cookies and the
	// next page load issues a fresh one.
	csrfSignKey   []byte
	inboundSem    chan struct{}
	inboundPerIP  *concurrentLimiter
	streamLimiter *concurrentLimiter
	waitLimiter   *concurrentLimiter
	// webauthn is the passkey ceremony service. It is nil when the deployment
	// has no usable relying-party id (e.g. a struct-literal test config with no
	// BASE_URL), in which case passkey routes report that they are unavailable.
	webauthn *auth.WebAuthnService
	// webauthnLoginLimiter bounds passkey login attempts per source address,
	// separate from the password limiter so one cannot exhaust the other.
	webauthnLoginLimiter *limiter
	// feedbackLimiter bounds feedback submissions per signed-in user.
	feedbackLimiter *limiter
	// remoteMailboxSvc is the shared remote-mailbox surface the HTTP layer
	// dispatches a standalone inbox's operations to. It is built lazily over
	// the app Service on first use, or installed by cmd/server / a test.
	remoteMailboxSvc *app.RemoteMailboxService
	remoteOnce       sync.Once
}

type ctxKey int

const principalKey ctxKey = 1
const csrfKey ctxKey = 2
const tzKey ctxKey = 3

func New(svc *app.Service, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	h := sha256.New()
	for _, b := range [][]byte{appJS, appCSS, logoHorizontalPNG, hermesConnectorPNG, openClawConnectorPNG, faviconICO, favicon16PNG, favicon32PNG, appleTouchIconPNG} {
		_, _ = h.Write(b)
	}
	sum := h.Sum(nil)
	// A process-local signing key for the pre-auth CSRF token. crypto/rand
	// failing is unrecoverable, so fail loudly rather than issue forgeable
	// tokens.
	csrfKey := make([]byte, 32)
	if _, err := rand.Read(csrfKey); err != nil {
		panic("httpapp: cannot read random bytes for the CSRF signing key: " + err.Error())
	}
	conc := svc.Config.InboundConcurrency
	if conc < 1 {
		conc = 32
	}
	srv := &Server{Service: svc, Relay: hermesrelay.New(svc), Log: log, csrfSignKey: csrfKey,
		loginLimiter:         newLimiter(svc.Config.LoginLimitPerMinute, time.Minute),
		keyLoginLimiter:      newLimiter(svc.Config.LoginLimitPerMinute, time.Minute),
		accountLoginLimiter:  newLimiter(svc.Config.LoginLimitPerMinute, time.Minute),
		passwordLimiter:      newLimiter(svc.Config.LoginLimitPerMinute, time.Minute),
		registerLimiter:      newLimiter(svc.Config.RegisterLimitPerMinute, time.Minute),
		setupLimiter:         newLimiter(svc.Config.RegisterLimitPerMinute, time.Minute),
		flashes:              newFlashStore(64, flashStoreMaxBytes),
		assetVersion:         fmt.Sprintf("%x", sum[:6]),
		inboundSem:           make(chan struct{}, conc),
		inboundPerIP:         newConcurrentLimiter(inboundPerIPLimit(conc)),
		streamLimiter:        newConcurrentLimiter(maxConcurrentLongLived),
		waitLimiter:          newConcurrentLimiter(maxConcurrentLongLived),
		webauthnLoginLimiter: newLimiter(svc.Config.LoginLimitPerMinute, time.Minute),
		feedbackLimiter:      newLimiter(feedbackPerHour, time.Hour)}
	// Passkeys require a browser secure context: an https origin, or a loopback
	// host. A plain-HTTP deployment reached by IP or hostname has no usable
	// WebAuthn origin, so the service is not built and every passkey ceremony
	// reports 501 rather than offering a button that cannot work.
	if rpID := svc.Config.WebAuthnRPID(); rpID != "" && svc.Config.SecureContext() {
		wa, err := auth.NewWebAuthnService(auth.WebAuthnConfig{
			RPDisplayName: "Mammoth Mail",
			RPID:          rpID,
			RPOrigins:     svc.Config.WebAuthnOrigins(),
		})
		if err == nil {
			srv.webauthn = wa
		} else if log != nil {
			log.Warn("passkeys disabled: could not initialise WebAuthn", "error", err)
		}
	}
	return srv
}

// assetURL returns a content-hashed asset path so a rebuilt binary always
// serves fresh JS instead of a stale browser cache.
func (s *Server) assetURL(name string) string {
	return "/assets/" + name + "?v=" + s.assetVersion
}

// staticURL returns a content-hashed path for a file served from the site root
// rather than /assets/ — the favicons and the touch icon. Browsers cache
// favicons far past normal asset lifetimes and ignore a plain reload, so
// without the version query a fixed icon stays invisible after deploy.
func (s *Server) staticURL(name string) string {
	return "/" + name + "?v=" + s.assetVersion
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	s.registerInbound(m)
	m.HandleFunc("GET /assets/app.js", s.asset)
	m.HandleFunc("GET /assets/app.css", s.stylesheet)
	m.HandleFunc("GET /assets/logo-horizontal.png", s.showLogo)
	m.HandleFunc("GET /assets/hermes-connector.png", s.showHermesConnectorIcon)
	m.HandleFunc("GET /assets/openclaw-connector.png", s.showOpenClawConnectorIcon)
	m.HandleFunc("GET /assets/tusk-mx-diagram.svg", s.showTuskMXDiagram)
	m.HandleFunc("GET /favicon.ico", s.showFaviconICO)
	m.HandleFunc("GET /favicon-16x16.png", s.showFavicon16)
	m.HandleFunc("GET /favicon-32x32.png", s.showFavicon32)
	m.HandleFunc("GET /apple-touch-icon.png", s.showAppleTouchIcon)
	m.HandleFunc("POST /relay/enroll", s.Relay.Enroll)
	m.HandleFunc("GET /relay", s.Relay.ServeWebSocket)

	// Human UI.
	m.HandleFunc("GET /", s.home)
	m.HandleFunc("GET /setup", s.setupGet)
	m.HandleFunc("POST /setup", s.withPreAuthCSRF(s.setupPost))
	m.HandleFunc("GET /register", s.registerGet)
	m.HandleFunc("POST /register", s.withPreAuthCSRF(s.registerPost))
	m.HandleFunc("GET /login", s.loginGet)
	m.HandleFunc("GET /login/key", s.keyLoginGet)
	m.HandleFunc("POST /login", s.withPreAuthCSRF(s.loginPost))
	m.HandleFunc("POST /login/key", s.withPreAuthCSRF(s.keyLoginPost))
	// Passkey login is a two-step ceremony. The one-use ceremony token travels
	// in the X-WebAuthn-Challenge header between begin and finish, so the body
	// stays reserved for the raw credential JSON. No pre-auth CSRF cookie is
	// needed: the ceremony's own origin/RP check authenticates the assertion.
	m.HandleFunc("POST /login/webauthn/begin", s.webauthnLoginBegin)
	m.HandleFunc("POST /login/webauthn/finish", s.webauthnLoginFinish)
	m.HandleFunc("POST /logout", s.withSession(s.withCSRF(s.logoutPost)))
	m.HandleFunc("GET /account", s.withSession(s.settingsGet))
	m.HandleFunc("POST /ui/account/settings", s.withSession(s.withCSRF(s.uiSettingsAccountBatch)))
	m.HandleFunc("POST /ui/account/settings/me", s.withSession(s.withCSRF(s.uiSettingsPersonalBatch)))
	m.HandleFunc("GET /ui/dashboard/preferences", s.withSession(s.uiDashboardPreferences))
	m.HandleFunc("POST /ui/dashboard/preferences", s.withSession(s.withCSRF(s.uiDashboardPreferences)))
	m.HandleFunc("POST /ui/account/account", s.withSession(s.withCSRF(s.uiSettingsAccount)))
	m.HandleFunc("POST /ui/account/email", s.withSession(s.withCSRF(s.uiSettingsEmail)))
	m.HandleFunc("POST /ui/account/password", s.withSession(s.withCSRF(s.uiSettingsPassword)))
	m.HandleFunc("POST /ui/account/passkeys/begin", s.withSession(s.withCSRF(s.uiPasskeyRegisterBegin)))
	m.HandleFunc("POST /ui/account/passkeys/finish", s.withSession(s.withCSRF(s.uiPasskeyRegisterFinish)))
	m.HandleFunc("POST /ui/account/passkeys/rename", s.withSession(s.withCSRF(s.uiPasskeyRename)))
	m.HandleFunc("POST /ui/account/passkeys/delete", s.withSession(s.withCSRF(s.uiPasskeyDelete)))
	m.HandleFunc("POST /ui/account/passkeys/password", s.withSession(s.withCSRF(s.uiPasskeyEnablePassword)))
	m.HandleFunc("POST /ui/account/trash-retention", s.withSession(s.withCSRF(s.uiSettingsTrashRetention)))
	m.HandleFunc("POST /ui/account/timezone", s.withSession(s.withCSRF(s.uiSettingsAccountTimezone)))
	m.HandleFunc("POST /ui/account/timezone/me", s.withSession(s.withCSRF(s.uiSettingsUserTimezone)))
	// System administrator plane (new accounts, all invitations).
	m.HandleFunc("GET /admin", s.withSession(s.adminPlane))
	m.HandleFunc("GET "+telemetryPath, s.withSession(s.telemetrySettingsGet))
	m.HandleFunc("POST /ui/admin/telemetry", s.withSession(s.withCSRF(s.uiTelemetryConsent)))
	m.HandleFunc("POST /ui/feedback", s.withSession(s.withCSRF(s.uiFeedbackSubmit)))
	m.HandleFunc("POST /ui/admin/invites", s.withSession(s.withCSRF(s.uiAdminCreateInvite)))
	m.HandleFunc("POST /ui/admin/invites/{id}/send", s.withSession(s.withCSRF(s.uiAdminSendInvite)))
	m.HandleFunc("POST /ui/admin/invites/{id}/reissue", s.withSession(s.withCSRF(s.uiAdminReissueInvite)))
	m.HandleFunc("POST /ui/admin/invites/{id}/revoke", s.withSession(s.withCSRF(s.uiAdminRevokeInvite)))
	m.HandleFunc("POST /ui/admin/accounts/{id}/quota", s.withSession(s.withCSRF(s.uiAdminSetQuota)))
	m.HandleFunc("POST /ui/domains/{id}/mx", s.withSession(s.withCSRF(s.uiAdminMXSave)))
	m.HandleFunc("POST /ui/domains/{id}/mx/clear", s.withSession(s.withCSRF(s.uiAdminMXClear)))
	// Account-owned Remote MX receiver (account Admin).
	m.HandleFunc("POST /ui/account/mx", s.withSession(s.withCSRF(s.uiAccountMXSave)))
	m.HandleFunc("POST /ui/account/mx/clear", s.withSession(s.withCSRF(s.uiAccountMXClear)))
	// Account page: mailer and mailbox-operator management.
	m.HandleFunc("POST /ui/account/mailer", s.withSession(s.withCSRF(s.uiAccountMailer)))
	m.HandleFunc("POST /ui/account/operators/invites", s.withSession(s.withCSRF(s.uiOperatorCreateInvite)))
	m.HandleFunc("POST /ui/account/operators/invites/{id}/send", s.withSession(s.withCSRF(s.uiOperatorSendInvite)))
	m.HandleFunc("POST /ui/account/operators/invites/{id}/reissue", s.withSession(s.withCSRF(s.uiOperatorReissueInvite)))
	m.HandleFunc("POST /ui/account/operators/invites/{id}/revoke", s.withSession(s.withCSRF(s.uiOperatorRevokeInvite)))
	m.HandleFunc("POST /ui/account/operators/{id}/roles", s.withSession(s.withCSRF(s.uiOperatorSetRoles)))
	m.HandleFunc("POST /ui/account/operators/{id}/delete", s.withSession(s.withCSRF(s.uiOperatorDelete)))
	// Invitation acceptance is pre-authentication: the token is the credential.
	m.HandleFunc("GET /invite/{token}", s.inviteGet)
	m.HandleFunc("POST /invite/{token}", s.withPreAuthCSRF(s.invitePost))
	m.HandleFunc("POST /ui/domains", s.withSession(s.withCSRF(s.uiCreateDomain)))
	m.HandleFunc("POST /ui/domains/{id}/catchall", s.withSession(s.withCSRF(s.uiDomainCatchAll)))
	m.HandleFunc("POST /ui/domains/{id}/sending", s.withSession(s.withCSRF(s.uiDomainSending)))
	m.HandleFunc("POST /ui/domains/{id}/sending/clear", s.withSession(s.withCSRF(s.uiDomainSendingClear)))
	m.HandleFunc("POST /ui/domains/{id}/sending/dkim/reveal", s.withSession(s.withCSRF(s.uiDomainSendingDKIMReveal)))
	m.HandleFunc("POST /ui/domains/{id}/sending/dkim/rotate", s.withSession(s.withCSRF(s.uiDomainSendingRotateDKIM)))
	m.HandleFunc("GET /ui/domains/{id}/sending/dkim/status", s.withSession(s.uiDomainSendingDKIMStatus))
	m.HandleFunc("POST /ui/domains/{id}/receiving", s.withSession(s.withCSRF(s.uiDomainReceiving)))
	m.HandleFunc("GET /ui/domains/{id}/receiving/worker", s.withSession(s.uiDomainReceivingWorker))
	m.HandleFunc("GET /ui/domains/{id}/receiving/setup", s.withSession(s.apiDomainReceiving))
	m.HandleFunc("PUT /ui/domains/{id}/receiving/setup", s.withSession(s.withCSRF(s.apiDomainReceiving)))
	m.HandleFunc("POST /ui/domains/{id}/receiving/setup", s.withSession(s.withCSRF(s.uiAntlerSettings)))
	m.HandleFunc("POST /ui/domains/{id}/receiving/clear", s.withSession(s.withCSRF(s.uiDomainReceivingClear)))
	m.HandleFunc("POST /ui/domains/{id}/receiving/regenerate", s.withSession(s.withCSRF(s.uiDomainReceivingRegenerate)))
	m.HandleFunc("GET /ui/domains/{id}/sending/deliveries", s.withSession(s.domainDeliveries))
	m.HandleFunc("GET /ui/clients/{id}/log", s.withSession(s.clientDeliveries))
	m.HandleFunc("POST /ui/domains/{id}/delete", s.withSession(s.withCSRF(s.uiDeleteDomain)))
	m.HandleFunc("POST /ui/inboxes", s.withSession(s.withCSRF(s.uiCreateInbox)))
	m.HandleFunc("POST /ui/inboxes/standalone", s.withSession(s.withCSRF(s.uiCreateStandalone)))
	m.HandleFunc("GET /ui/inboxes/standalone/new", s.withSession(s.uiStandaloneWizard))
	m.HandleFunc("GET /ui/connections/one", s.withSession(s.uiOne))
	m.HandleFunc("POST /ui/connections/one/config", s.withSession(s.withCSRF(s.uiOneSave)))
	m.HandleFunc("POST /ui/connections/one/reconnect", s.withSession(s.withCSRF(s.uiOneReconnect)))
	m.HandleFunc("POST /ui/connections/one/import", s.withSession(s.withCSRF(s.uiOneImport)))
	m.HandleFunc("POST /ui/oauth/microsoft/begin", s.withSession(s.withCSRF(s.uiMicrosoftBegin)))
	m.HandleFunc("POST /ui/oauth/microsoft/finish", s.withSession(s.withCSRF(s.uiMicrosoftFinish)))
	m.HandleFunc("GET /ui/oauth/google/info", s.withSession(s.uiGoogleInfo))
	m.HandleFunc("POST /ui/oauth/google/begin", s.withSession(s.withCSRF(s.uiGoogleBegin)))
	m.HandleFunc("POST /ui/oauth/google/finish", s.withSession(s.withCSRF(s.uiGoogleFinish)))
	m.HandleFunc("GET /ui/oauth/google/callback", s.withSession(s.uiGoogleFinish))
	m.HandleFunc("POST /ui/inboxes/{id}/edit", s.withSession(s.withCSRF(s.uiUpdateInbox)))
	// Common folder management for both inbox kinds (session + CSRF).
	m.HandleFunc("POST /ui/inboxes/{id}/folders", s.withSession(s.withCSRF(s.uiInboxFolderCreate)))
	m.HandleFunc("POST /ui/inboxes/{id}/labels", s.withSession(s.withCSRF(s.uiMailboxLabelCreate)))
	m.HandleFunc("POST /ui/inboxes/{id}/labels/{labelId}/rename", s.withSession(s.withCSRF(s.uiMailboxLabelRename)))
	m.HandleFunc("POST /ui/inboxes/{id}/labels/{labelId}/delete", s.withSession(s.withCSRF(s.uiMailboxLabelDelete)))
	m.HandleFunc("POST /ui/inboxes/{id}/folders/{folderId}/rename", s.withSession(s.withCSRF(s.uiInboxFolderRename)))
	m.HandleFunc("POST /ui/inboxes/{id}/folders/{folderId}/delete", s.withSession(s.withCSRF(s.uiInboxFolderDelete)))
	// Standalone remote connector setup.
	m.HandleFunc("GET /ui/inboxes/{id}/remote", s.withSession(s.uiInboxRemoteSettings))
	m.HandleFunc("POST /ui/inboxes/{id}/remote/settings", s.withSession(s.withCSRF(s.uiInboxRemoteSettingsSave)))
	m.HandleFunc("POST /ui/inboxes/{id}/remote/roles/{role}", s.withSession(s.withCSRF(s.uiInboxRemoteRoleCreate)))
	// Quick, user-triggered sync of a standalone inbox (the reload button).
	m.HandleFunc("POST /ui/inboxes/{id}/sync", s.withSession(s.withCSRF(s.uiInboxSync)))
	// Approvals (authoring) settings: the type selector and notify override.
	m.HandleFunc("POST /ui/inboxes/{id}/authoring", s.withSession(s.withCSRF(s.uiInboxAuthoringSave)))
	m.HandleFunc("POST /ui/inboxes/{id}/auto-actions", s.withSession(s.withCSRF(s.uiInboxAutoActions)))
	m.HandleFunc("POST /ui/inboxes/{id}/delete", s.withSession(s.withCSRF(s.uiDeleteInbox)))
	m.HandleFunc("POST /ui/inboxes/{id}/access/keys", s.withSession(s.withCSRF(s.uiInboxAccessCreateKey)))
	m.HandleFunc("POST /ui/inboxes/{id}/access/keys/{keyID}/remove", s.withSession(s.withCSRF(s.uiInboxAccessRemoveKey)))
	m.HandleFunc("POST /ui/inboxes/{id}/access/users", s.withSession(s.withCSRF(s.uiInboxAccessAddUser)))
	m.HandleFunc("POST /ui/inboxes/{id}/access/users/{userID}/remove", s.withSession(s.withCSRF(s.uiInboxAccessRemoveUser)))
	m.HandleFunc("POST /ui/inboxes/{id}/access/invites", s.withSession(s.withCSRF(s.uiInboxAccessInvite)))
	m.HandleFunc("POST /ui/inboxes/{id}/access/invites/{inviteID}/revoke", s.withSession(s.withCSRF(s.uiInboxAccessRevokeInvite)))
	m.HandleFunc("POST /ui/keys", s.withSession(s.withCSRF(s.uiCreateKey)))
	m.HandleFunc("POST /ui/keys/{id}/edit", s.withSession(s.withCSRF(s.uiUpdateKey)))
	m.HandleFunc("POST /ui/keys/{id}/rotate", s.withSession(s.withCSRF(s.uiRotateKey)))
	m.HandleFunc("POST /ui/keys/{id}/delete", s.withSession(s.withCSRF(s.uiDeleteKey)))
	m.HandleFunc("POST /ui/smtp-clients/{id}/edit", s.withSession(s.withCSRF(s.uiUpdateSMTPClient)))
	m.HandleFunc("POST /ui/smtp-clients/{id}/rotate", s.withSession(s.withCSRF(s.uiRotateSMTPClient)))
	m.HandleFunc("POST /ui/smtp-clients/{id}/delete", s.withSession(s.withCSRF(s.uiDeleteSMTPClient)))
	m.HandleFunc("POST /ui/hermes/{id}/edit", s.withSession(s.withCSRF(s.uiUpdateHermes)))
	m.HandleFunc("POST /ui/hermes/{id}/delete", s.withSession(s.withCSRF(s.uiDeleteHermes)))
	m.HandleFunc("POST /ui/openclaw/{id}/edit", s.withSession(s.withCSRF(s.uiUpdateHermes)))
	m.HandleFunc("POST /ui/openclaw/{id}/delete", s.withSession(s.withCSRF(s.uiDeleteHermes)))
	m.HandleFunc("POST /ui/openclaw/setup/{id}/cancel", s.withSession(s.withCSRF(s.uiCancelRelaySetup)))
	m.HandleFunc("POST /ui/webhooks/{id}/edit", s.withSession(s.withCSRF(s.uiUpdateWebhook)))
	m.HandleFunc("POST /ui/webhooks/{id}/rotate", s.withSession(s.withCSRF(s.uiRotateWebhook)))
	m.HandleFunc("POST /ui/webhooks/{id}/toggle", s.withSession(s.withCSRF(s.uiToggleWebhook)))
	m.HandleFunc("POST /ui/webhooks/{id}/delete", s.withSession(s.withCSRF(s.uiDeleteWebhook)))
	m.HandleFunc("GET /ui/messages/{id}", s.withSession(s.uiMessage))
	m.HandleFunc("GET /ui/messages/{id}/body", s.withSession(s.uiRemoteMessageBody))
	m.HandleFunc("GET /ui/messages/{id}/attachments/{part}", s.withSession(s.uiRemoteMessageAttachment))
	m.HandleFunc("GET /ui/inboxes/{id}", s.withSession(s.uiInbox))
	m.HandleFunc("GET /ui/inboxes/{id}/folder", s.withSession(s.folderMailboxView))
	m.HandleFunc("GET /ui/inboxes/{id}/sent", s.withSession(s.uiSent))
	m.HandleFunc("GET /ui/inboxes/{id}/spam", s.withSession(s.uiSpam))
	m.HandleFunc("GET /ui/inboxes/{id}/trash", s.withSession(s.uiTrash))
	m.HandleFunc("GET /ui/inboxes/{id}/label", s.withSession(s.uiLabel))
	m.HandleFunc("POST /ui/inboxes/{id}/trash/empty", s.withSession(s.withCSRF(s.uiInboxTrashEmpty)))
	m.HandleFunc("GET /ui/inboxes/{id}/drafts", s.withSession(s.uiDrafts))
	m.HandleFunc("POST /ui/inboxes/{id}/drafts/bulk", s.withSession(s.withCSRF(s.uiDraftsBulk)))
	m.HandleFunc("GET /ui/inboxes/{id}/drafts/{draftId}/edit", s.withSession(s.uiDraftEdit))
	m.HandleFunc("POST /ui/inboxes/{id}/drafts/{draftId}/save", s.withSession(s.withCSRF(s.uiDraftSave)))
	m.HandleFunc("POST /ui/inboxes/{id}/drafts/{draftId}/delete", s.withSession(s.withCSRF(s.uiDraftDelete)))
	m.HandleFunc("POST /ui/inboxes/{id}/drafts/{draftId}/request-send", s.withSession(s.withCSRF(s.uiDraftRequestSend)))
	m.HandleFunc("POST /ui/inboxes/{id}/drafts/{draftId}/approve", s.withSession(s.withCSRF(s.uiDraftApprove)))
	m.HandleFunc("POST /ui/inboxes/{id}/drafts/{draftId}/reject", s.withSession(s.withCSRF(s.uiDraftReject)))
	m.HandleFunc("POST /ui/inboxes/{id}/drafts/{draftId}/cancel-send-request", s.withSession(s.withCSRF(s.uiDraftCancelSendRequest)))
	m.HandleFunc("GET /ui/inboxes/{id}/outbox", s.withSession(s.uiOutbox))
	m.HandleFunc("POST /ui/inboxes/{id}/outbox/{msgId}/retry", s.withSession(s.withCSRF(s.uiOutboxRetry)))
	m.HandleFunc("POST /ui/inboxes/{id}/outbox/{msgId}/delete", s.withSession(s.withCSRF(s.uiOutboxDelete)))
	m.HandleFunc("GET /ui/inboxes/{id}/compose", s.withSession(s.uiCompose))
	m.HandleFunc("POST /ui/inboxes/{id}/send", s.withSession(s.withCSRF(s.uiComposeSend)))
	m.HandleFunc("POST /ui/inboxes/{id}/bulk", s.withSession(s.withCSRF(s.uiBulk)))
	m.HandleFunc("GET /ui/messages/{id}/reply", s.withSession(s.uiReplyForm))
	m.HandleFunc("POST /ui/messages/{id}/reply", s.withSession(s.withCSRF(s.uiReplySend)))
	m.HandleFunc("GET /ui/messages/{id}/reply-all", s.withSession(s.uiReplyAllForm))
	m.HandleFunc("POST /ui/messages/{id}/reply-all", s.withSession(s.withCSRF(s.uiReplyAllSend)))
	m.HandleFunc("GET /ui/messages/{id}/forward", s.withSession(s.uiForwardForm))
	m.HandleFunc("POST /ui/messages/{id}/forward", s.withSession(s.withCSRF(s.uiForwardSend)))
	m.HandleFunc("POST /ui/messages/{id}/delete", s.withSession(s.withCSRF(s.uiMessageDelete)))
	m.HandleFunc("POST /ui/messages/{id}/restore", s.withSession(s.withCSRF(s.uiMessageRestore)))
	m.HandleFunc("POST /ui/messages/{id}/purge", s.withSession(s.withCSRF(s.uiMessagePurge)))
	m.HandleFunc("POST /ui/messages/{id}/read", s.withSession(s.withCSRF(s.uiMessageRead)))
	m.HandleFunc("POST /ui/messages/{id}/spam", s.withSession(s.withCSRF(s.uiMessageSpam)))
	m.HandleFunc("POST /ui/messages/{id}/labels", s.withSession(s.withCSRF(s.uiMessageLabels)))
	m.HandleFunc("POST /ui/messages/{id}/move", s.withSession(s.withCSRF(s.uiMessageMove)))
	m.HandleFunc("GET /ui/messages/{id}/html", s.withSession(s.uiMessageHTML))
	m.HandleFunc("GET /ui/attachments/{id}", s.withSession(s.uiAttachment))
	m.HandleFunc("GET /ui/attachments/{id}/inline", s.withSession(s.uiAttachmentInline))

	// Live UI updates: a session-authenticated durable event stream plus a
	// small role-scoped snapshot the browser reconciles against, and a mailbox
	// list fragment the browser swaps in place.
	m.HandleFunc("GET /ui/events/stream", s.withSession(s.uiEventsStream))
	m.HandleFunc("GET /ui/state", s.withSession(s.uiState))
	m.HandleFunc("GET /ui/actions", s.withSession(s.uiActionQueue))
	m.HandleFunc("POST /ui/actions/{id}", s.withSession(s.withCSRF(s.uiActionQueue)))
	m.HandleFunc("GET /ui/inboxes/{id}/live", s.withSession(s.uiInboxLive))

	// Discovery.
	m.HandleFunc("GET /.well-known/mail-api", s.discovery)
	m.HandleFunc("GET /agent", s.agentGuide)
	m.HandleFunc("GET /docs", s.docsRedirect)
	m.HandleFunc("GET /robots.txt", s.robotstxt)
	m.HandleFunc("GET /openapi.json", s.openapi)
	// Versioned health path so /v1/health and /health agree. Unauthenticated
	// and deliberately outside v1Routes, so it is not part of the bearer API.
	m.HandleFunc("GET /v1/health", s.health)
	m.HandleFunc("GET /examples/python", s.pythonExample)
	m.HandleFunc("GET /examples/bash", s.bashExample)
	m.HandleFunc("GET /examples/curl", s.curlExample)

	// Authenticated agent API. The single registration table is also the
	// authoritative surface checked against internal/apispec by the route
	// coverage test; never register a /v1 route outside it.
	api := func(h http.HandlerFunc) http.HandlerFunc { return s.withBearer(h) }
	for _, rt := range v1Routes {
		m.HandleFunc(rt.pattern, api(rt.bind(s)))
	}

	// Installation-management API. These routes edit installation-wide state
	// (currently the MX receiver) and authenticate with the system
	// administrator's cookie session, never a bearer API key: an account-scoped
	// key must not reach them. Writes additionally require a CSRF token. They
	// are the second registration table checked against internal/apispec.
	for _, rt := range sessionRoutes {
		m.HandleFunc(rt.pattern, s.withInstallSession(rt.bind(s)))
	}

	return s.httpsRedirect(s.securityHeaders(withRequestTiming(s.Log, s.recoverer(m))))
}

// apiRoute is one authenticated API registration: a ServeMux pattern and the
// method value that serves it.
type apiRoute struct {
	pattern string
	handler func(*Server, http.ResponseWriter, *http.Request)
}

// bind turns a method expression into the handler for one server instance.
func (rt apiRoute) bind(s *Server) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { rt.handler(s, w, r) }
}

// v1Routes is the single registration list for the authenticated API. It is
// the code-side half of the auto-discovery contract: internal/apispec holds the
// documentation table and a test fails when the two disagree.
var v1Routes = []apiRoute{
	{"GET /v1/actions", (*Server).uiActionQueue},
	{"GET /v1/actions/{id}", (*Server).apiAction},
	{"POST /v1/actions/{id}", (*Server).uiActionQueue},
	{"GET /v1/bootstrap", (*Server).apiBootstrap},
	{"GET /v1/limits", (*Server).apiLimits},
	{"GET /v1/account/settings", (*Server).apiAccountSettings},
	{"PATCH /v1/account/settings", (*Server).apiAccountSettings},
	{"GET /v1/admin/account/mx", (*Server).apiAccountMXReceiver},
	{"PUT /v1/admin/account/mx", (*Server).apiAccountMXReceiver},
	{"DELETE /v1/admin/account/mx", (*Server).apiAccountMXReceiver},
	{"GET /v1/inboxes", (*Server).apiInboxes},
	{"POST /v1/inboxes", (*Server).apiInboxes},
	{"GET /v1/inboxes/{id}", (*Server).apiInbox},
	{"PATCH /v1/inboxes/{id}", (*Server).apiInbox},
	{"DELETE /v1/inboxes/{id}", (*Server).apiInbox},
	{"POST /v1/inboxes/{id}/trash/empty", (*Server).apiInboxTrashEmpty},
	// Common mailbox surface (domain and standalone through one dispatch).
	{"GET /v1/inboxes/{id}/folders", (*Server).apiInboxFolders},
	{"POST /v1/inboxes/{id}/folders", (*Server).apiInboxFoldersWrite},
	{"PATCH /v1/inboxes/{id}/folders/{folderId}", (*Server).apiInboxFolderItem},
	{"DELETE /v1/inboxes/{id}/folders/{folderId}", (*Server).apiInboxFolderItem},
	{"GET /v1/inboxes/{id}/messages", (*Server).apiInboxMessages},
	{"GET /v1/inboxes/{id}/messages/{messageId}", (*Server).apiInboxMessage},
	{"GET /v1/inboxes/{id}/messages/{messageId}/content", (*Server).apiInboxMessageContent},
	{"GET /v1/inboxes/{id}/messages/{messageId}/attachments/{part}", (*Server).apiInboxMessageAttachment},
	{"GET /v1/inboxes/{id}/threads", (*Server).apiInboxThreads},
	{"GET /v1/inboxes/{id}/threads/{threadId}", (*Server).apiInboxThread},
	{"GET /v1/inboxes/{id}/search", (*Server).apiInboxSearch},
	{"GET /v1/inboxes/{id}/labels", (*Server).apiInboxLabels},
	{"GET /v1/inboxes/{id}/label-catalog", (*Server).apiMailboxLabelCatalog},
	{"POST /v1/inboxes/{id}/label-catalog", (*Server).apiMailboxLabelCreate},
	{"PATCH /v1/inboxes/{id}/label-catalog/{labelId}", (*Server).apiMailboxLabelItem},
	{"DELETE /v1/inboxes/{id}/label-catalog/{labelId}", (*Server).apiMailboxLabelItem},
	{"POST /v1/inboxes/{id}/messages/{messageId}/labels", (*Server).apiUnifiedMessageLabels},
	{"POST /v1/inboxes/{id}/messages/{messageId}/move", (*Server).apiMoveMessage},
	{"GET /v1/inboxes/{id}/remote", (*Server).apiInboxRemoteGet},
	{"PUT /v1/inboxes/{id}/remote", (*Server).apiInboxRemoteSave},
	{"POST /v1/inboxes/{id}/remote/test", (*Server).apiInboxRemoteTest},
	{"POST /v1/inboxes/{id}/remote/refresh", (*Server).apiInboxRemoteRefresh},
	{"POST /v1/inboxes/{id}/remote/roles/{role}", (*Server).apiInboxRemoteRole},
	{"GET /v1/inboxes/{id}/authoring", (*Server).apiInboxAuthoringGet},
	{"PUT /v1/inboxes/{id}/authoring", (*Server).apiInboxAuthoringSet},
	{"GET /v1/inboxes/{id}/handoffs", (*Server).apiInboxHandoffs},
	// openagent.email terminology compatibility.
	{"GET /v1/identities", (*Server).apiIdentities},
	{"POST /v1/identities", (*Server).apiIdentities},
	{"DELETE /v1/identities/{address}", (*Server).apiIdentityDelete},

	{"GET /v1/messages", (*Server).apiMessages},
	{"GET /v1/messages/wait", (*Server).apiMessagesWait},
	{"POST /v1/messages/wait", (*Server).apiMessagesWait},
	{"GET /v1/messages/{id}", (*Server).apiMessage},
	{"PATCH /v1/messages/{id}", (*Server).apiMessage},
	{"DELETE /v1/messages/{id}", (*Server).apiMessage},
	{"POST /v1/messages/{id}/seen", (*Server).apiSeen},
	{"POST /v1/messages/{id}/restore", (*Server).apiMessageRestore},
	{"DELETE /v1/messages/{id}/purge", (*Server).apiMessagePurge},
	{"GET /v1/messages/{id}/attachments", (*Server).apiMessageAttachments},
	{"GET /v1/messages/{id}/attachments/{part}", (*Server).apiMessageAttachmentPart},
	{"GET /v1/messages/{id}/content", (*Server).apiMessageContent},
	{"POST /v1/messages/{id}/reply", (*Server).apiReply},
	{"POST /v1/messages/{id}/forward", (*Server).apiForward},
	{"GET /v1/attachments/{id}", (*Server).apiAttachment},
	{"GET /v1/threads", (*Server).apiThreads},
	{"GET /v1/threads/{id}", (*Server).apiThread},
	{"GET /v1/threads/{id}/messages", (*Server).apiThreadMessages},
	{"GET /v1/search", (*Server).apiSearch},
	{"GET /v1/labels", (*Server).apiLabels},
	{"GET /v1/events", (*Server).apiEvents},
	{"GET /v1/events/wait", (*Server).apiEventsWait},
	{"GET /v1/events/stream", (*Server).apiEventsStream},
	{"POST /v1/send", (*Server).apiSend},

	{"GET /v1/drafts", (*Server).apiDrafts},
	{"POST /v1/drafts", (*Server).apiDrafts},
	{"GET /v1/drafts/{id}", (*Server).apiDraft},
	{"PATCH /v1/drafts/{id}", (*Server).apiDraft},
	{"DELETE /v1/drafts/{id}", (*Server).apiDraft},
	{"POST /v1/drafts/{id}/send", (*Server).apiDraftSend},
	{"POST /v1/drafts/{id}/request-send", (*Server).apiDraftRequestSend},
	{"POST /v1/drafts/{id}/cancel-send-request", (*Server).apiDraftCancelSendRequest},
	{"POST /v1/drafts/{id}/approve", (*Server).apiDraftApprove},
	{"POST /v1/drafts/{id}/reject", (*Server).apiDraftReject},
	{"GET /v1/drafts/{id}/send-request", (*Server).apiDraftSendRequest},
	{"POST /v1/drafts/{id}/attachments", (*Server).apiDraftAttachments},
	{"GET /v1/drafts/{id}/attachments", (*Server).apiDraftAttachments},
	{"GET /v1/drafts/{id}/attachments/{attId}", (*Server).apiDraftAttachmentContent},
	{"DELETE /v1/drafts/{id}/attachments/{attId}", (*Server).apiDraftAttachment},
	{"GET /v1/send-requests", (*Server).apiSendRequests},

	{"GET /v1/outbox", (*Server).apiOutbox},
	{"POST /v1/outbox/{id}/retry", (*Server).apiOutboxRetry},
	{"DELETE /v1/outbox/{id}", (*Server).apiOutboxDelete},

	{"GET /v1/admin/domains", (*Server).apiDomains},
	{"POST /v1/admin/domains", (*Server).apiDomains},
	{"PATCH /v1/admin/domains/{id}", (*Server).apiDomain},
	{"DELETE /v1/admin/domains/{id}", (*Server).apiDomain},
	{"GET /v1/admin/keys", (*Server).apiKeys},
	{"POST /v1/admin/keys", (*Server).apiKeys},
	{"DELETE /v1/admin/keys/{id}", (*Server).apiKey},
	{"GET /v1/admin/domains/{id}/sending", (*Server).apiDomainSending},
	{"PUT /v1/admin/domains/{id}/sending", (*Server).apiDomainSending},
	{"DELETE /v1/admin/domains/{id}/sending", (*Server).apiDomainSending},
	{"GET /v1/admin/domains/{id}/receiving", (*Server).apiDomainReceiving},
	{"PUT /v1/admin/domains/{id}/receiving", (*Server).apiDomainReceiving},
	{"DELETE /v1/admin/domains/{id}/receiving", (*Server).apiDomainReceiving},
	{"GET /v1/admin/domains/{id}/sending/deliveries", (*Server).apiDomainSendingDeliveries},
	{"GET /v1/admin/domains/{id}/receiving/deliveries", (*Server).apiDomainReceivingDeliveries},
	{"POST /v1/admin/hermes/enroll", (*Server).apiHermesEnroll},
	{"GET /v1/admin/hermes", (*Server).apiHermesList},
	{"PUT /v1/admin/hermes/{id}", (*Server).apiHermesConnection},
	{"DELETE /v1/admin/hermes/{id}", (*Server).apiHermesDelete},
	{"POST /v1/admin/openclaw/enroll", (*Server).apiOpenClawEnroll},
	{"POST /v1/admin/openclaw/setup-code", (*Server).apiOpenClawSetupCode},
	{"GET /v1/admin/openclaw", (*Server).apiOpenClawList},
	{"PUT /v1/admin/openclaw/{id}", (*Server).apiOpenClawConnection},
	{"DELETE /v1/admin/openclaw/{id}", (*Server).apiOpenClawDelete},
	{"GET /v1/admin/clients", (*Server).apiClients},
	{"GET /v1/admin/clients/webhooks", (*Server).apiWebhookClients},
	{"POST /v1/admin/clients/webhooks", (*Server).apiWebhookClients},
	{"PUT /v1/admin/clients/webhooks/{id}", (*Server).apiWebhookClient},
	{"DELETE /v1/admin/clients/webhooks/{id}", (*Server).apiWebhookClient},
	{"POST /v1/admin/clients/webhooks/{id}/rotate", (*Server).apiWebhookRotate},
	{"POST /v1/admin/clients/webhooks/{id}/enabled", (*Server).apiWebhookEnable},
}

// sessionRoutes is the registration list for installation-management API
// routes that authenticate with a system administrator's cookie session
// instead of a bearer key. It is the second half of the auto-discovery
// contract; internal/apispec marks these entries with Auth "session" and a
// test fails when the two disagree.
var sessionRoutes = []apiRoute{
	{"GET /v1/admin/mx", (*Server).apiMXReceiver},
	{"PUT /v1/admin/mx", (*Server).apiMXReceiver},
	{"DELETE /v1/admin/mx", (*Server).apiMXReceiver},
}

// RegisteredAPIRoutes returns the authenticated /v1 registrations as
// "METHOD /path" strings, for the route coverage test. It is the live half of
// the auto-discovery contract documented in internal/apispec.
func (s *Server) RegisteredAPIRoutes() []string {
	out := make([]string, 0, len(v1Routes))
	for _, rt := range v1Routes {
		out = append(out, rt.pattern)
	}
	return out
}

// RegisteredSessionRoutes returns the session-authenticated installation
// registrations as "METHOD /path" strings, for the route coverage test.
func (s *Server) RegisteredSessionRoutes() []string {
	out := make([]string, 0, len(sessionRoutes))
	for _, rt := range sessionRoutes {
		out = append(out, rt.pattern)
	}
	return out
}

// InboundHandler serves only the health check and the authenticated provider
// webhook ingest routes. An operator can expose a dedicated port for this
// handler so inbound mail providers reach the ingest connector without the
// API, UI, or Relay WebSocket being available on that port.
func (s *Server) InboundHandler() http.Handler {
	m := http.NewServeMux()
	s.registerInbound(m)
	// MX routes are only on the dedicated inbound connector, never the main
	// API/UI listener, so an operator can expose just the connector to the edge.
	return s.securityHeaders(s.recoverer(m))
}

func (s *Server) registerInbound(m *http.ServeMux) {
	m.HandleFunc("POST "+app.MicrosoftPushPath, s.microsoftPush)
	m.HandleFunc("GET /healthz", s.health)
	m.HandleFunc("GET /health", s.health)
	// Canonical Mailgun receive endpoint. The suffix selects raw MIME delivery.
	m.HandleFunc("POST /internal/ingest/mailgun/raw-mime", s.mailgunIngest)
	m.HandleFunc("POST /internal/ingest/{provider}", s.ingestInbound)
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if x := recover(); x != nil {
				// Log only the panic type: the raw value can embed request data
				// (and therefore secrets), and logs are a common export channel.
				s.Log.Error("panic recovered", "type", fmt.Sprintf("%T", x))
				writeError(w, 500, "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
		w.Header().Set("Link", `</.well-known/mail-api>; rel="help"; title="Agents: GET /.well-known/mail-api for API reference"`)
		// HSTS is only meaningful on a deployment that requires HTTPS; the
		// redirect middleware runs over plaintext, so this is reached only on
		// a TLS request (or a trusted proxy-reported HTTPS request).
		if s.Service.Config.ForceHTTPS {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		s.applyNoIndex(w, r)
		next.ServeHTTP(w, r)
	})
}

// applyNoIndex asks crawlers to skip the human UI when NOINDEX is enabled. It
// is applied here rather than per-handler so new UI pages are covered by
// default, and it deliberately skips the REST API and the discovery document:
// those exist to be found by the agents this server is built for, and
// suppressing them would break the bootstrap path that a noindex deployment
// still depends on. The header is a hint only — a determined scraper ignores
// it — so this is hygiene, not an access control.
func (s *Server) applyNoIndex(w http.ResponseWriter, r *http.Request) {
	if !s.Service.Config.NoIndex {
		return
	}
	p := r.URL.Path
	if strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/.well-known/") || p == "/openapi.json" || p == "/robots.txt" {
		return
	}
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
}

// robotstxt serves a blanket disallow while NOINDEX is enabled and 404s
// otherwise, so an indexing deployment gets a normal "no robots.txt" response
// instead of a file that disagrees with its policy.
func (s *Server) robotstxt(w http.ResponseWriter, r *http.Request) {
	if !s.Service.Config.NoIndex {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = io.WriteString(w, "User-agent: *\nDisallow: /\n")
}

func (s *Server) asset(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(appJS)
}

// stylesheet serves the embedded UI stylesheet. Its URL carries the content
// hash (assetURL), so it is cached as immutable like app.js.
func (s *Server) stylesheet(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "text/css; charset=utf-8", "public, max-age=31536000, immutable", appCSS)
}

func serveBlob(w http.ResponseWriter, contentType, cacheControl string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	_, _ = w.Write(body)
}

// dataPath resolves a stored relative path beneath DataDir through the shared
// containment guard, so a raw path that escaped the data root (today only
// possible by a future code path storing a client-supplied value) cannot turn a
// read or remove into arbitrary file access.
func (s *Server) dataPath(rel string) (string, error) {
	return safepath.Join(s.Service.Config.DataDir, rel)
}

// removeDataFile removes a stored relative path beneath DataDir after the
// containment guard; an empty or escaping path is ignored rather than removed.
func (s *Server) removeDataFile(rel string) {
	if strings.TrimSpace(rel) == "" {
		return
	}
	if path, err := s.dataPath(rel); err == nil {
		_ = os.Remove(path)
	}
}

func (s *Server) showLogo(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "image/png", "public, max-age=31536000, immutable", logoHorizontalPNG)
}
func (s *Server) showHermesConnectorIcon(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "image/png", "public, max-age=86400", hermesConnectorPNG)
}
func (s *Server) showOpenClawConnectorIcon(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "image/png", "public, max-age=86400", openClawConnectorPNG)
}
func (s *Server) showTuskMXDiagram(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "image/svg+xml", "public, max-age=31536000, immutable", tuskMXDiagramSVG)
}
func (s *Server) showFaviconICO(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "image/x-icon", "public, max-age=86400", faviconICO)
}
func (s *Server) showFavicon16(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "image/png", "public, max-age=86400", favicon16PNG)
}
func (s *Server) showFavicon32(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "image/png", "public, max-age=86400", favicon32PNG)
}
func (s *Server) showAppleTouchIcon(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "image/png", "public, max-age=86400", appleTouchIconPNG)
}

func principal(r *http.Request) model.Principal {
	v, _ := r.Context().Value(principalKey).(model.Principal)
	return v
}

// principalFromContext is the context-only counterpart of principal, for helper
// functions that receive a context rather than a request.
func principalFromContext(ctx context.Context) model.Principal {
	v, _ := ctx.Value(principalKey).(model.Principal)
	return v
}
func csrf(r *http.Request) string { v, _ := r.Context().Value(csrfKey).(string); return v }

// requestTZ returns the effective display time zone for a request, defaulting
// to UTC when no session zone was resolved.
func requestTZ(r *http.Request) *time.Location {
	if v, ok := r.Context().Value(tzKey).(*time.Location); ok && v != nil {
		return v
	}
	return time.UTC
}

// withTimezone resolves and attaches the effective display zone for a principal
// so renderers can format timestamps without another query.
func withTimezone(ctx context.Context, p model.Principal) context.Context {
	return context.WithValue(ctx, tzKey, timezone.Resolve(p.Timezone, ""))
}

// preAuthCSRFCookie carries the pre-auth double-submit CSRF token.
const preAuthCSRFCookie = "mmm_csrf"

// defaultBodyLimit caps a session POST body when no configured message size is
// available (zero-value config in tests). It matches the default
// MaxMessageBytes class so legitimate compose traffic is never rejected while
// unbounded bodies remain impossible.
const defaultBodyLimit = 26 << 20

// signPreAuthCSRF returns raw with an HMAC signature appended. The pre-auth
// flow is a double-submit check, so the cookie value is echoed in the form.
// Signing it stops an attacker who controls a sibling subdomain from planting a
// known cookie value (same-site, so SameSite=Lax does not block it) and pairing
// it with a forged form field: without the signing key the attacker cannot
// produce a valid signature.
func (s *Server) signPreAuthCSRF(raw string) string {
	mac := hmac.New(sha256.New, s.csrfSignKey)
	_, _ = mac.Write([]byte(raw))
	return raw + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// validPreAuthCSRF reports whether v is a signed pre-auth token this server
// issued. raw contains only base64url characters (no "."), so splitting on the
// last "." is unambiguous.
func (s *Server) validPreAuthCSRF(v string) bool {
	i := strings.LastIndexByte(v, '.')
	if i <= 0 || i == len(v)-1 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(v[i+1:])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.csrfSignKey)
	_, _ = mac.Write([]byte(v[:i]))
	return hmac.Equal(sig, mac.Sum(nil))
}

func (s *Server) setPreAuthCSRF(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(preAuthCSRFCookie); err == nil && s.validPreAuthCSRF(c.Value) {
		return c.Value
	}
	raw, err := auth.RandomToken(24)
	if err != nil {
		return ""
	}
	tok := s.signPreAuthCSRF(raw)
	http.SetCookie(w, &http.Cookie{Name: preAuthCSRFCookie, Value: tok, Path: "/", HttpOnly: true, Secure: s.cookieSecure(r), SameSite: http.SameSiteLaxMode, MaxAge: 3600})
	return tok
}
func preAuthCSRF(r *http.Request) string {
	c, err := r.Cookie(preAuthCSRFCookie)
	if err != nil {
		return ""
	}
	return c.Value
}
func (s *Server) withPreAuthCSRF(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got := r.Form.Get("_csrf")
		want := preAuthCSRF(r)
		if got == "" || want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 || !s.validPreAuthCSRF(want) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Add("Vary", "Cookie")
			w.WriteHeader(http.StatusForbidden)
			s.render(w, r, `<section class="card"><h1>Unable to verify your sign-in request</h1><p>Refresh the page containing the form and try again. If this keeps happening, make sure cookies are enabled.</p><p><strong>Self-hosting?</strong> Check that <code>BASE_URL</code> matches the address you use to open Mammoth Mail, including <code>http://</code> or <code>https://</code>. An HTTPS base URL can prevent sign-in when you access the app over HTTP.</p><a href="/login">Return to sign in</a></section>`, pageData{Title: "Unable to verify your sign-in request"})
			return
		}
		next(w, r)
	}
}

func (s *Server) withBearer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := strings.TrimSpace(r.Header.Get("Authorization"))
		if len(h) < 8 || !strings.EqualFold(h[:7], "Bearer ") {
			w.Header().Set("WWW-Authenticate", `Bearer realm="mail-api"`)
			writeError(w, 401, "bearer API key required")
			return
		}
		p, err := s.Service.Store.APIKeyPrincipal(r.Context(), strings.TrimSpace(h[7:]))
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="mail-api"`)
			writeError(w, 401, "invalid API key")
			return
		}
		ctx := context.WithValue(r.Context(), principalKey, p)
		ctx = store.WithInboxLogActor(ctx, "api", p)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) withSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("mmm_session")
		if err != nil {
			s.expiredSession(w, r)
			return
		}
		p, cval, err := s.Service.Store.SessionPrincipal(r.Context(), c.Value)
		if err != nil {
			s.expiredSession(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), principalKey, p)
		ctx = context.WithValue(ctx, csrfKey, cval)
		ctx = withTimezone(ctx, p)
		source := "ui"
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") {
			source = "api"
		}
		ctx = store.WithInboxLogActor(ctx, source, p)
		next(w, r.WithContext(ctx))
	}
}

// expiredSession handles a request whose session is missing or expired. For a
// safe method it redirects to the login page. For a state-changing POST it also
// preserves the submitted content when it is a compose/reply/forward form, so a
// long message typed just as the session lapsed is not lost, and carries a
// post-login `next` back to that form. Every other POST gets a plain
// "session expired" notice.
func (s *Server) expiredSession(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		redirectLogin(w, r)
		return
	}
	if next, tok := s.preserveComposeOnExpiry(w, r); next != "" {
		dest := "/login?next=" + url.QueryEscape(next)
		if tok != "" {
			dest += "&_flash=" + url.QueryEscape(tok)
		}
		http.Redirect(w, r, dest, http.StatusSeeOther)
		return
	}
	dest := "/login"
	if tok := s.putFlash(w, r, authFlash{Title: "Log In", Error: "Your session expired. Please sign in and try again."}, 96); tok != "" {
		dest += "?_flash=" + url.QueryEscape(tok)
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

// preserveComposeOnExpiry recognizes a compose/reply/forward POST and stores its
// fields in a compose flash so they survive the login round-trip. It returns the
// post-login GET path and the flash token (both empty when the request is not a
// compose form or the body cannot be read). Only a recently expired, unrevoked
// session record may preserve a draft. A fabricated cookie is rejected before
// reading the body, and the form must carry that session's CSRF token.
func (s *Server) preserveComposeOnExpiry(w http.ResponseWriter, r *http.Request) (next, token string) {
	c, err := r.Cookie("mmm_session")
	if err != nil {
		return "", ""
	}
	p, want, err := s.Service.Store.ExpiredSessionDraftPrincipal(r.Context(), c.Value)
	if err != nil {
		return "", ""
	}
	ctx := context.WithValue(r.Context(), principalKey, p)
	r = r.WithContext(ctx)
	path := r.URL.Path
	var title, cancel string
	switch {
	case strings.HasSuffix(path, "/send") && strings.Contains(path, "/ui/inboxes/"):
		// POST /ui/inboxes/{id}/send -> GET /ui/inboxes/{id}/compose
		next = strings.TrimSuffix(path, "/send") + "/compose"
		title = "New message"
		cancel = strings.TrimSuffix(path, "/send")
	case strings.HasSuffix(path, "/reply"):
		next, title, cancel = path, "Reply", strings.TrimSuffix(path, "/reply")
	case strings.HasSuffix(path, "/reply-all"):
		next, title, cancel = path, "Reply all", strings.TrimSuffix(path, "/reply-all")
	case strings.HasSuffix(path, "/forward"):
		next, title, cancel = path, "Forward", strings.TrimSuffix(path, "/forward")
	default:
		return "", ""
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.Service.Config.MaxMessageBytes+1<<20)
	if err := r.ParseMultipartForm(4 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		// The body could not be read; still route back to the form with the
		// notice rather than losing the destination.
		return next, ""
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	got := r.PostForm.Get("_csrf")
	if want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return next, ""
	}
	in := app.SendInput{
		InboxID:     r.PathValue("id"),
		FromAddress: strings.TrimSpace(r.Form.Get("sender")),
		To:          formAddresses(r, "to"),
		CC:          formAddresses(r, "cc"),
		BCC:         formAddresses(r, "bcc"),
		ReplyTo:     formAddresses(r, "reply_to"),
		Subject:     strings.TrimSpace(r.Form.Get("subject")),
		Text:        r.Form.Get("text"),
	}
	if atts, err := s.formAttachments(r); err == nil {
		in.Attachments = atts
	} else {
		return next, ""
	}
	if strings.HasPrefix(path, "/ui/messages/") {
		in.InboxID = ""
	}
	if v, ok := s.peekFlash(r, r.Form.Get("_flash")); ok {
		if old, ok := v.(composeFlash); ok {
			in.Attachments = append(in.Attachments, old.Input.Attachments...)
		}
	}
	f := composeFlash{Title: title, Action: path, Cancel: cancel, Input: in}
	return next, s.putFlash(w, r, f, composeFlashSize(f))
}
func (s *Server) withCSRF(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Bound the body before any read, so every session POST — including ones
		// whose handlers never read the body — has a hard cap on both the memory
		// ParseForm buffers and the multipart temp files the decorators parse.
		// The budget matches the compose handlers: a message body plus
		// attachments, headroom included.
		var bodyLimit int64 = defaultBodyLimit
		if s.Service != nil && s.Service.Config.MaxMessageBytes > 0 {
			bodyLimit = s.Service.Config.MaxMessageBytes + 1<<20
		}
		r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
		_ = r.ParseForm()
		got := r.Form.Get("_csrf")
		// ParseForm does not read multipart/form-data bodies, so a compose or
		// reply form (which carries files) would otherwise never expose its
		// hidden _csrf field. Parse the multipart body with a bounded memory
		// budget so the token can be read from the form field rather than from
		// a query string, which would leak it into proxy and access logs.
		if got == "" && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			if err := r.ParseMultipartForm(4 << 20); err == nil && r.MultipartForm != nil {
				defer func() { _ = r.MultipartForm.RemoveAll() }()
				got = r.Form.Get("_csrf")
			}
		}
		if got == "" {
			got = r.Header.Get("X-CSRF-Token")
		}
		want := csrf(r)
		if len(got) == 0 || len(want) == 0 || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{Name: "mmm_session", Value: token, Path: "/", HttpOnly: true, Secure: s.cookieSecure(r), SameSite: http.SameSiteLaxMode, MaxAge: int(s.Service.Config.SessionTTL.Seconds())})
}

// keySessionTTL bounds a browser session derived from an API key. It is never
// longer than the ordinary session TTL but is capped at 24h, because a machine
// credential is more likely to be shared or pasted than a password.
func (s *Server) keySessionTTL() time.Duration {
	if ttl := s.Service.Config.SessionTTL; ttl > 0 && ttl < 24*time.Hour {
		return ttl
	}
	return 24 * time.Hour
}

func (s *Server) setKeySessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{Name: "mmm_session", Value: token, Path: "/", HttpOnly: true, Secure: s.cookieSecure(r), SameSite: http.SameSiteLaxMode, MaxAge: int(s.keySessionTTL().Seconds())})
}
func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "mmm_session", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.cookieSecure(r), SameSite: http.SameSiteLaxMode})
}

// cookieSecure marks cookies Secure when the deployment is served over HTTPS.
// The canonical origin is BaseURL: when it is https the deployment is intended
// to be reached over TLS, so cookies are always Secure. That is deliberate even
// for a request that arrives over plain HTTP behind a TLS-terminating proxy
// with no configured trusted proxy, where the per-request signal is absent but
// the browser will still store and send the cookie over the HTTPS origin. The
// previous per-request gate (r.TLS or a trusted proxy's X-Forwarded-Proto) left
// the common proxy setup with non-Secure session and CSRF cookies.
func (s *Server) cookieSecure(r *http.Request) bool {
	return strings.HasPrefix(strings.ToLower(s.Service.Config.BaseURL), "https://")
}
func redirectLogin(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func writeError(w http.ResponseWriter, status int, msg string) {
	code := "request_failed"
	switch {
	case status == 400:
		code = "invalid_request"
	case status == 401:
		code = "unauthorized"
	case status == 403 && msg == "admin required":
		code = "admin_required"
	case status == 403 && msg == "sender not allowed":
		code = "sender_not_allowed"
	case status == 403:
		code = "forbidden"
	case status == 404:
		code = "not_found"
	case status == 409:
		code = "conflict"
	case status == 429:
		code = "rate_limited"
	case status == 504:
		code = "timeout"
	case status == 507:
		code = "storage_quota_exceeded"
	case status >= 500:
		code = "internal_error"
	}
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeJSONLimit(w, r, v, 2<<20)
}
func decodeJSONLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, 400, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

// decodeJSONOptionalLimit decodes an optional JSON body. An absent or empty body
// is accepted and leaves v untouched, because these endpoints keep a meaningful
// all-defaults behaviour when no body is sent (POST /v1/messages/{id}/seen marks
// the message read). A body that is present but malformed is still rejected with
// 400, so a typo cannot silently fall back to those defaults.
//
// Unknown fields are tolerated here, unlike decodeJSONLimit: these handlers take
// loose client input from several integrations and must not start rejecting
// previously accepted requests.
func decodeJSONOptionalLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	if r.Body == nil {
		return true
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		writeError(w, 400, "invalid JSON: "+err.Error())
		return false
	}
	return true
}
func mapStoreError(w http.ResponseWriter, err error) {
	var notAllowed *app.RecipientsNotAllowedError
	switch {
	case errors.As(err, &notAllowed):
		// The unlisted addresses are named so a client can tell its operator
		// exactly which recipient the inbox's send allow list refused.
		writeJSON(w, 403, map[string]any{"error": notAllowed.Error(), "code": "recipient_not_allowed", "recipients": notAllowed.Recipients})
	case errors.Is(err, app.ErrApprovalNeedsPerson):
		writeJSON(w, 403, map[string]string{"error": err.Error(), "code": "approval_needs_person"})
	case errors.Is(err, store.ErrSenderNotAllowed):
		writeError(w, 403, "sender not allowed")
	case errors.Is(err, store.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		writeError(w, 404, "not found")
	case errors.Is(err, store.ErrForbidden):
		writeError(w, 403, "forbidden")
	case errors.Is(err, store.ErrDomainNameConflict):
		// A duplicate domain name is a deliberate, actionable conflict: name it
		// rather than answering a bare "conflict".
		writeError(w, 409, err.Error())
	case errors.Is(err, store.ErrUncertainDelivery):
		writeError(w, 409, err.Error())
	case errors.Is(err, store.ErrConflict):
		writeError(w, 409, "conflict")
	case errors.Is(err, store.ErrQuota):
		writeError(w, 507, "storage quota exceeded")
	case errors.Is(err, app.ErrInvalidConfig):
		writeError(w, 400, err.Error())
	case errors.Is(err, store.ErrInvalidSearchQuery):
		// Bad client input (control bytes in the query), not an engine fault —
		// answer 400 rather than letting it fall through to the 500 branch.
		writeError(w, 400, err.Error())
	case errors.Is(err, app.ErrReplyFromSpam):
		writeError(w, 409, err.Error())
	case errors.Is(err, app.ErrRateLimited):
		writeError(w, 429, err.Error())
	case isInternalStoreError(err):
		// A storage-engine or filesystem fault must not leak its raw text
		// (schema, query state, on-disk paths) to the client. Record it and
		// answer generically.
		slog.Error("internal store error", "error", err)
		writeError(w, 500, "internal error")
	default:
		// Errors produced deliberately by validation keep their message; they
		// carry no engine detail.
		writeError(w, 400, err.Error())
	}
}

// isInternalStoreError reports whether an error originates in the storage
// engine or filesystem rather than in validated client input. The local cgo
// SQLite driver reports engine faults with a "sqlite" prefix, and a path error
// exposes an on-disk location, so both are answered generically rather than
// echoed back.
func isInternalStoreError(err error) bool {
	if err == nil {
		return false
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return true
	}
	for _, prefix := range []string{"sqlite error", "sqlite:", "sqlite "} {
		if strings.Contains(err.Error(), prefix) {
			return true
		}
	}
	return false
}
func adminOnly(w http.ResponseWriter, p model.Principal) bool {
	if !p.Admin {
		writeError(w, 403, "admin required")
		return false
	}
	return true
}

// intQuery parses an integer query parameter. A value that is present but not
// an integer is rejected with 400 rather than silently defaulted; an absent
// value yields def with ok=true.
func intQuery(w http.ResponseWriter, r *http.Request, name string, def int) (int, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		writeError(w, 400, "invalid "+name+": must be an integer")
		return 0, false
	}
	return v, true
}

// limitQuery parses the limit query parameter. It defaults to the standard page
// size and rejects anything that is not an integer of at least 1, so a negative
// or zero limit cannot be silently rewritten to the default.
func limitQuery(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return limits.PageSizeDefault, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		writeError(w, 400, "invalid limit: must be an integer")
		return 0, false
	}
	if v < 1 {
		writeError(w, 400, "invalid limit: must be at least 1")
		return 0, false
	}
	return v, true
}

// boolQuery parses an optional boolean query parameter. A value that is present
// but not a boolean is rejected with 400; an absent value yields nil.
func boolQuery(w http.ResponseWriter, r *http.Request, name string) (*bool, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return nil, true
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		writeError(w, 400, "invalid "+name+": must be a boolean")
		return nil, false
	}
	return &b, true
}

// forwardedProto returns the last X-Forwarded-Proto value, lowercased. An
// appending proxy preserves attacker-supplied leading entries, so only the
// value closest to us (the one our trusted proxy wrote) is meaningful. Callers
// must check trustForwarded first.
func forwardedProto(r *http.Request) string {
	parts := strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if p := strings.ToLower(strings.TrimSpace(parts[i])); p != "" {
			return p
		}
	}
	return ""
}

// trustForwarded reports whether proxy headers may be believed for this request:
// either trusted globally or sent by a configured trusted proxy.
func (s *Server) trustForwarded(r *http.Request) bool {
	return s.Service.Config.TrustProxyHeaders || s.Service.Config.IsTrustedProxy(r.RemoteAddr)
}

// isWebSocketUpgrade reports whether r is a WebSocket upgrade handshake, using
// the same two-header test gorilla/websocket applies before it upgrades: an
// Upgrade token of "websocket" and a Connection token of "upgrade".
func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, value := range r.Header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// requestBaseURL derives the public origin a discovery document was fetched
// from, so /openapi.json advertises the host the caller actually reached
// instead of trusting BASE_URL config. It honours X-Forwarded-Proto when proxy
// headers are trusted, forces https when FORCE_HTTPS is set, and falls back to
// the configured BaseURL when the request carries no Host.
func (s *Server) requestBaseURL(r *http.Request) string {
	scheme := "http"
	switch {
	case s.Service.Config.ForceHTTPS:
		scheme = "https"
	case r.TLS != nil:
		scheme = "https"
	case s.trustForwarded(r):
		if p := forwardedProto(r); p != "" {
			scheme = p
		}
	}
	if r.Host == "" {
		return s.Service.Config.BaseURL
	}
	return scheme + "://" + r.Host
}

// httpsRedirect sends plaintext requests to HTTPS when the deployment expects
// TLS (FORCE_HTTPS). The target host is always the canonical BASE_URL host:
// r.Host is attacker-controlled, so using it would let a forged Host header
// turn the 308 into a phishing redirect or poison caches. The inbound webhook
// connector and health checks are untouched so providers and orchestrators are
// never redirected. Discovery documents (/openapi.json, /examples/*) still
// advertise the request origin; only the redirect is canonical.
func (s *Server) httpsRedirect(next http.Handler) http.Handler {
	if !s.Service.Config.ForceHTTPS {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil || (s.trustForwarded(r) && forwardedProto(r) == "https") {
			next.ServeHTTP(w, r)
			return
		}
		// A WebSocket client cannot follow an http->https 308, and a TLS-
		// terminating front may omit X-Forwarded-Proto on upgrade requests, which
		// would 308 the relay and surface as "scheme isn't ws or wss" on retry.
		// Only a trusted proxy may pass an upgrade through: a direct cleartext
		// caller to a mistakenly published port is still redirected, and the
		// enrollment POST is deliberately excluded because it returns a fresh
		// relay secret (D141).
		if r.Method == http.MethodGet && r.URL.Path == "/relay" && isWebSocketUpgrade(r) && s.trustForwarded(r) {
			next.ServeHTTP(w, r)
			return
		}
		switch r.URL.Path {
		case "/health", "/healthz", "/v1/health":
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/internal/") {
			next.ServeHTTP(w, r)
			return
		}
		host := s.Service.Config.BaseHost()
		if host == "" {
			// Unreachable via config.Load (BASE_URL is validated), but never
			// redirect to an attacker-controlled Host: fail the request.
			writeError(w, 500, "redirect misconfigured")
			return
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusPermanentRedirect)
	})
}

// health is the liveness response shared by /healthz, /health and /v1/health.
// The build identity travels with it so a deployed container can be identified
// without shell access.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"status": "ok", "build": s.Service.Config.Build})
}

// docsRedirect points the conventional /docs path at the served agent guide.
func (s *Server) docsRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/agent", http.StatusFound)
}

// apiLimits returns the same limits block advertised by discovery, so a client
// that only knows the /v1 surface can still discover the caps.
func (s *Server) apiLimits(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.discoveryLimits())
}

// apiAccountSettings reads or updates account-level mailbox preferences. The
// only preference today is trash_retention_days (0 = never auto-purge;
// otherwise trashed messages are permanently purged by the maintenance sweep
// once older than the window). It requires an account Admin: a mailbox Owner
// scoped to a subset of inboxes must not change a setting that is applied
// account-wide (a per-inbox override is the mailbox-scoped alternative).
func (s *Server) apiAccountSettings(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !p.CanAdministerAccount() {
		writeError(w, 403, "forbidden")
		return
	}
	switch r.Method {
	case http.MethodGet:
		days, err := s.Service.Store.GetTrashRetention(r.Context(), p)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		tz, err := s.Service.Store.GetAccountTimezone(r.Context(), p)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"trash_retention_days": days, "timezone": tz})
	case http.MethodPatch:
		var in struct {
			TrashRetentionDays *int    `json:"trash_retention_days"`
			Timezone           *string `json:"timezone"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if in.TrashRetentionDays == nil && in.Timezone == nil {
			writeError(w, 400, "no settings to update")
			return
		}
		out := map[string]any{}
		if in.TrashRetentionDays != nil {
			if err := s.Service.Store.SetTrashRetention(r.Context(), p, *in.TrashRetentionDays); err != nil {
				mapStoreError(w, err)
				return
			}
			out["trash_retention_days"] = *in.TrashRetentionDays
		}
		if in.Timezone != nil {
			tz := strings.TrimSpace(*in.Timezone)
			if err := s.Service.Store.SetAccountTimezone(r.Context(), p, tz); err != nil {
				mapStoreError(w, err)
				return
			}
			out["timezone"] = tz
		}
		writeJSON(w, 200, out)
	}
}

// clientIP returns the rate-limit identity for a request. When the peer is a
// trusted proxy, the X-Forwarded-For chain is walked from the right (closest
// to us): trusted entries are stripped and the first untrusted address is
// returned. A proxy that appends rather than scrubs attacker-supplied XFF
// would otherwise let a caller pick its own limit key by prepending a fake
// leftmost entry. With a single trusted hop the last entry is the
// proxy-observed client. Invalid entries are skipped; when nothing usable
// remains, the peer address is returned. When the peer is not trusted, XFF is
// ignored entirely.
//
// Under the legacy TRUST_PROXY_HEADERS trust-all mode there is no trusted set
// to strip against, so the last entry is used. That mode requires the proxy to
// overwrite (not append to) XFF; prefer TRUSTED_PROXIES.
func clientIP(r *http.Request, cfg config.Config) string {
	peer := remoteIP(r.RemoteAddr)
	if !cfg.IsTrustedProxy(r.RemoteAddr) {
		return peer
	}
	addrs := parseXFF(r.Header.Get("X-Forwarded-For"))
	if len(addrs) == 0 {
		return peer
	}
	if len(cfg.TrustedProxies) == 0 {
		// Legacy trust-all: no set to strip against. Take the entry closest
		// to us, which the (overwrite-required) proxy wrote.
		return addrs[len(addrs)-1].String()
	}
	for i := len(addrs) - 1; i >= 0; i-- {
		if !prefixContains(cfg.TrustedProxies, addrs[i]) {
			return addrs[i].String()
		}
	}
	// Every entry is a trusted proxy address: the last one is the
	// proxy-observed client.
	return addrs[len(addrs)-1].String()
}

// rateLimitKey normalizes a client identity for rate limiting. An IPv6 client
// usually controls a whole /64 (a residential prefix), so keying on the full
// address lets one caller rotate addresses within its prefix and burn distinct
// limiter entries, which eventually makes the limiter fail closed for every
// client. Masking IPv6 to /64 makes the whole prefix one bucket. IPv4 and
// unparsable values are returned unchanged.
func rateLimitKey(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if !addr.Is6() {
		return addr.String()
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return addr.String()
	}
	return prefix.String()
}

// remoteIP extracts the host part of a host:port remote address, tolerating
// bare IPs, missing ports and IPv6 zones.
func remoteIP(remoteAddr string) string {
	trimmed := strings.TrimSpace(remoteAddr)
	if trimmed == "" {
		return remoteAddr
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		if h := strings.TrimSpace(host); h != "" {
			return h
		}
		return trimmed
	}
	// Bare IP without a port (common in tests).
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return addr.String()
	}
	return trimmed
}

// sameOrigin reports whether a state-changing request comes from the same
// origin as the page that served it. It is a defence-in-depth check for the
// first-run setup claim, on top of the pre-auth CSRF token: a cross-site POST
// is refused even if a CSRF token were somehow reused. It trusts the standard
// Fetch metadata when present and otherwise falls back to comparing the Origin
// header's host against the request Host. A missing Origin with no
// Sec-Fetch-Site (some non-browser clients) is allowed, since CSRF still
// applies and those clients cannot rely on ambient browser credentials.
func (s *Server) sameOrigin(r *http.Request) bool {
	// Sec-Fetch-Site is set by browsers and cannot be forged by page script.
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))) {
	case "same-origin", "none":
		return true
	case "same-site", "cross-site":
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// parseXFF splits an X-Forwarded-For header into valid addresses, closest last.
// Entries may carry ports ("1.2.3.4:5678") or IPv6 zones; unparseable entries
// are skipped so a garbage token cannot become a limit key.
func parseXFF(header string) []netip.Addr {
	var out []netip.Addr
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if host, _, err := net.SplitHostPort(part); err == nil {
			part = strings.TrimSpace(host)
		}
		// Strip brackets and a trailing zone for parsing; keep the zone off
		// the returned key so fe80::1%eth0 and fe80::1 match.
		part = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(part), "]"), "[")
		if i := strings.LastIndex(part, "%"); i >= 0 {
			part = part[:i]
		}
		if addr, err := netip.ParseAddr(part); err == nil {
			out = append(out, addr.WithZone(""))
		}
	}
	return out
}

func prefixContains(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// maxTrackedIPs bounds the number of distinct rate-limit keys held at once so
// a caller rotating X-Forwarded-For cannot grow the map without limit.
const maxTrackedIPs = 1 << 16

// argonAdmissionTimeout bounds how long an unauthenticated password login waits
// for one of the process-wide Argon2 admission slots. Four slots at 64 MiB each
// is the memory ceiling; a login that cannot get a slot within this window is
// shed with a 503 rather than queued indefinitely behind a flood. Inline
// password, registration and reset paths keep the blocking acquire.
const argonAdmissionTimeout = 5 * time.Second

type limiter struct {
	mu        sync.Mutex
	max       int
	window    time.Duration
	m         map[string]*limitEntry
	lastSweep time.Time
}
type limitEntry struct {
	start time.Time
	n     int
}

func newLimiter(max int, w time.Duration) *limiter {
	if max <= 0 {
		max = 1 << 30
	}
	return &limiter{max: max, window: w, m: map[string]*limitEntry{}}
}
func (l *limiter) Allow(k string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	// Opportunistically drop entries whose window has elapsed so long-lived
	// processes do not accumulate one entry per client ever seen.
	if now.Sub(l.lastSweep) >= l.window {
		l.sweepLocked(now)
		l.lastSweep = now
	}
	if e := l.m[k]; e != nil {
		if now.Sub(e.start) >= l.window {
			l.m[k] = &limitEntry{start: now, n: 1}
			return true
		}
		if e.n >= l.max {
			return false
		}
		e.n++
		return true
	}
	if len(l.m) >= maxTrackedIPs {
		l.sweepLocked(now)
		if len(l.m) >= maxTrackedIPs {
			// Fail closed: refuse new keys rather than grow without bound.
			return false
		}
	}
	l.m[k] = &limitEntry{start: now, n: 1}
	return true
}

// sweepLocked removes entries whose window has elapsed. Callers must hold mu.
func (l *limiter) sweepLocked(now time.Time) {
	for k, e := range l.m {
		if now.Sub(e.start) >= l.window {
			delete(l.m, k)
		}
	}
}

// Reset clears the bucket for a key, so a successful login does not count
// against the account's throttle window.
func (l *limiter) Reset(k string) {
	l.mu.Lock()
	delete(l.m, k)
	l.mu.Unlock()
}

// maxConcurrentLongLived bounds the number of simultaneous SSE streams and
// long-polls a single credential may hold, so one key cannot exhaust server
// connections while a request is parked.
const maxConcurrentLongLived = 16

// inboundPerIPLimit caps how many of the shared inbound slots one source address
// may hold at once. The inbound semaphore is taken before the provider's
// signature is verified (Mailgun's signature is in the form body, so the body
// must be read first), which means an unauthenticated caller can take slots. A
// per-IP cap stops one source from holding all of them and starving real
// deliveries, without changing the signature-before-body ordering.
func inboundPerIPLimit(conc int) int {
	if conc < 2 {
		return 1
	}
	// A quarter of the pool, at least 2, so one source cannot monopolize it but
	// a legitimate provider fan-out still has room.
	limit := conc / 4
	if limit < 2 {
		limit = 2
	}
	if limit >= conc {
		limit = conc - 1
	}
	return limit
}

// concurrentLimiter bounds the number of in-flight long-lived requests a single
// credential may hold at once. Unlike limiter it counts live work and releases
// when the request ends, so it tracks concurrency rather than a rate.
type concurrentLimiter struct {
	mu   sync.Mutex
	max  int
	live map[string]int
}

func newConcurrentLimiter(max int) *concurrentLimiter {
	if max <= 0 {
		max = 1
	}
	return &concurrentLimiter{max: max, live: map[string]int{}}
}

// acquire reserves a slot for key, reporting false when the cap is reached.
func (l *concurrentLimiter) acquire(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.live[key] >= l.max {
		return false
	}
	l.live[key]++
	return true
}

// release returns a slot previously taken by acquire.
func (l *concurrentLimiter) release(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := l.live[key]; n <= 1 {
		delete(l.live, key)
		return
	}
	l.live[key]--
}

// credentialKey identifies the credential behind a request for per-key
// concurrency accounting: a UI session, an API key, or a user principal.
func credentialKey(p model.Principal) string {
	if scopes := p.Scopes(); len(scopes) > 0 {
		return strings.Join(scopes, "|")
	}
	return "anonymous"
}

func idemKey(r *http.Request) string { return strings.TrimSpace(r.Header.Get("Idempotency-Key")) }
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
