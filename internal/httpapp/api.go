package httpapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dellarb/mammothmail/internal/apispec"
	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/auth"
	"github.com/dellarb/mammothmail/internal/htmlsanitize"
	"github.com/dellarb/mammothmail/internal/idgen"
	"github.com/dellarb/mammothmail/internal/limits"
	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/transport"
	"github.com/dellarb/mammothmail/internal/transport/netutil"
)

func (s *Server) discovery(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"name":        "Mammoth Mail",
		"api_version": "v1",
		"api_base":    "/v1",
		"build":       s.Service.Config.Build,
		"auth": map[string]string{
			"scheme":     "bearer",
			"header":     "Authorization",
			"key_prefix": "mmm_",
		},
		"agent_guide": "/agent",
		"openapi":     "/openapi.json",
		"reference":   "/agent",
		"examples": map[string]string{
			"python": "/examples/python",
			"bash":   "/examples/bash",
			"curl":   "/examples/curl",
		},
		"bootstrap":    "/v1/bootstrap",
		"capabilities": []string{"inboxes", "identities", "messages", "threads", "search", "folders", "labels", "attachments", "events", "drafts", "draft-approval", "outbox", "send", "send-any-in-domain", "hermes-relay"},
		"limits":       s.discoveryLimits(),
	})
}

// discoveryLimits advertises the pagination, size and rate bounds a client
// needs to page safely and to set retry expectations. Pagination values come
// from the same constants the store clamps with, so the advertised numbers
// cannot drift from behaviour; the rest are runtime config.
func (s *Server) discoveryLimits() map[string]any {
	return map[string]any{
		"page_size_default":    limits.PageSizeDefault,
		"page_size_max_list":   limits.PageSizeMaxList,
		"page_size_max_events": limits.PageSizeMaxEvents,
		"message_bytes_max":    s.Service.Config.MaxMessageBytes,
		"attachment_bytes_max": s.Service.Config.MaxMessageBytes,
		"send_per_minute":      s.Service.Config.SendLimitPerMinute,
		"login_per_minute":     s.Service.Config.LoginLimitPerMinute,
		"storage_quota_bytes":  s.Service.Config.DefaultQuotaBytes,
	}
}
func (s *Server) agentGuide(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	fmt.Fprint(w, apispec.RenderAgentGuide(apispec.Routes()))
}

// pythonExample serves the embedded Python client. It is not content-hashed,
// so it must not use the immutable asset cache policy.
func (s *Server) pythonExample(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "text/x-python; charset=utf-8", "no-cache", clientWithBase(pythonClient, s.requestBaseURL(r)))
}

// bashExample serves the embedded Bash client.
func (s *Server) bashExample(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "text/x-shellscript; charset=utf-8", "no-cache", clientWithBase(bashClient, s.requestBaseURL(r)))
}

// clientWithBase rewrites the embedded client's default base URL to the origin
// the caller reached, so a client downloaded from an instance talks to that
// instance by default instead of localhost. The source keeps its localhost
// default for running the file directly on the host.
//
// The replacement lands inside a double-quoted string literal in a shell
// script, so the origin is validated before interpolation: Go's host header
// rules permit `$(`/`${}` (command substitution), which would embed executable
// shell in the served script. Only a plain HTTP(S) origin with a DNS name or IP
// literal and an optional numeric port is accepted; anything else keeps the
// localhost default.
func clientWithBase(src []byte, base string) []byte {
	if base == "" {
		return src
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return src
	}
	host := u.Host
	for i := 0; i < len(host); i++ {
		c := host[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '-' || c == ':' || c == '[' || c == ']') {
			return src
		}
	}
	if u.Hostname() == "" {
		return src
	}
	if net.ParseIP(u.Hostname()) == nil && strings.ContainsAny(u.Hostname(), ":[]") {
		return src
	}
	if port := u.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return src
		}
	}
	out := bytes.ReplaceAll(src, []byte(`DEFAULT_BASE_URL = "http://localhost:8081"`), []byte(`DEFAULT_BASE_URL = "`+base+`"`))
	return bytes.ReplaceAll(out, []byte(`DEFAULT_BASE_URL="http://localhost:8081"`), []byte(`DEFAULT_BASE_URL="`+base+`"`))
}

// curlExample serves the embedded curl scenario cookbook.
func (s *Server) curlExample(w http.ResponseWriter, r *http.Request) {
	serveBlob(w, "text/plain; charset=utf-8", "no-cache", curlCookbook)
}
func (s *Server) openapi(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, apispec.RenderOpenAPI(s.requestBaseURL(r), apispec.Routes()))
}

func (s *Server) apiBootstrap(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	boxes, err := s.Service.Store.ListInboxes(r.Context(), p)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	// The account's enabled catch-alls are the inboxes a domain-wide send is
	// honoured from: an account Admin key holds the grant implicitly on each of
	// them, and any other key holds it only where its own binding carries the
	// flag. The domain name comes with them, so a client knows which domain the
	// widened `sender` rule covers.
	catchAlls, err := s.Service.Store.ListEnabledCatchAlls(r.Context(), p.AccountID)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"account_id": p.AccountID, "admin": p.Admin, "mailbox_roles": p.MailboxRoles, "permissions": effectiveMailboxPermissions(p, boxes, catchAlls), "inboxes": boxes, "events": map[string]string{"list": "/v1/events", "wait": "/v1/events/wait", "stream": "/v1/events/stream"}, "limits": s.discoveryLimits()})
}

type mailboxPermissions struct {
	Role       string `json:"role"`
	CanRead    bool   `json:"can_read"`
	CanDraft   bool   `json:"can_draft"`
	CanSend    bool   `json:"can_send"`
	CanApprove bool   `json:"can_approve"`
	// SendAnyInDomain reports that this principal may send from any address on
	// the inbox's domain, not only its primary or managed aliases. When true,
	// SendAnyDomain names that domain and a `sender` in POST /v1/send may use any
	// local part on it.
	SendAnyInDomain bool   `json:"send_any_in_domain"`
	SendAnyDomain   string `json:"send_any_domain,omitempty"`
}

func effectiveMailboxPermissions(p model.Principal, boxes []model.Inbox, catchAlls map[string]string) map[string]mailboxPermissions {
	out := make(map[string]mailboxPermissions, len(boxes))
	for _, box := range boxes {
		role := p.Role(box.ID)
		if p.Admin {
			role = "admin"
		}
		perm := mailboxPermissions{
			Role:       role,
			CanRead:    p.CanRead(box.ID),
			CanDraft:   p.CanAssist(box.ID),
			CanSend:    p.CanOwn(box.ID),
			CanApprove: p.CanOwn(box.ID),
		}
		// A domain-wide send is advertised only where it would be honoured: the
		// key holds the grant — explicitly, or implicitly as an account Admin
		// key — and the inbox is its domain's enabled catch-all. A web session
		// holds no key, so it never has the grant.
		granted := p.DomainSend[box.ID] || (p.Admin && p.APIKeyID != "")
		if domain, ok := catchAlls[box.ID]; ok && granted {
			perm.SendAnyInDomain = true
			perm.SendAnyDomain = domain
		}
		out[box.ID] = perm
	}
	return out
}

func (s *Server) apiInboxes(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	switch r.Method {
	case http.MethodGet:
		boxes, err := s.Service.Store.ListInboxes(r.Context(), p)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, boxes)
	case http.MethodPost:
		if !adminOnly(w, p) {
			return
		}
		var in struct {
			Kind        string `json:"kind"`
			DomainID    string `json:"domain_id"`
			LocalPart   string `json:"local_part"`
			Localpart   string `json:"localpart"`
			DisplayName string `json:"display_name"`
			// Standalone fields (kind="standalone").
			Address   string `json:"address"`
			Namespace string `json:"namespace"`
			Remote    *struct {
				Host     string `json:"host"`
				Port     int    `json:"port"`
				Username string `json:"username"`
				Security string `json:"security"`
				SMTPHost string `json:"smtp_host"`
				SMTPPort int    `json:"smtp_port"`
				SMTPUser string `json:"smtp_username"`
				SMTPSec  string `json:"smtp_security"`
			} `json:"remote"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if strings.EqualFold(strings.TrimSpace(in.Kind), model.InboxKindStandalone) {
			var remote *model.RemoteConnection
			if in.Remote != nil && strings.TrimSpace(in.Remote.Host) != "" {
				remote = &model.RemoteConnection{Host: in.Remote.Host, Port: in.Remote.Port, Username: in.Remote.Username, Security: in.Remote.Security}
				if strings.TrimSpace(in.Remote.SMTPHost) != "" {
					remote.SMTP = &model.RemoteSMTP{Host: in.Remote.SMTPHost, Port: in.Remote.SMTPPort, Username: in.Remote.SMTPUser, Security: in.Remote.SMTPSec}
				}
			}
			box, err := s.Service.Store.CreateStandaloneInbox(r.Context(), p.AccountID, store.StandaloneCreate{
				DisplayName: in.DisplayName, Address: in.Address, Namespace: in.Namespace, Remote: remote,
			})
			if err != nil {
				mapStoreError(w, err)
				return
			}
			writeJSON(w, 201, box)
			return
		}
		local := in.LocalPart
		if local == "" {
			local = in.Localpart
		}
		box, err := s.Service.Store.CreateInbox(r.Context(), p.AccountID, in.DomainID, local, in.DisplayName)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 201, box)
	}
}
func (s *Server) apiInbox(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodGet:
		v, err := s.Service.Store.GetInbox(r.Context(), p, id)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, v)
	case http.MethodPatch:
		if !p.CanOwn(id) && !p.Admin {
			writeError(w, 403, "forbidden")
			return
		}
		var in struct {
			DisplayName            *string            `json:"display_name"`
			AllowCustomFromName    *bool              `json:"allow_custom_from_name"`
			Enabled                *bool              `json:"enabled"`
			AllowedSenders         *[]string          `json:"allowed_senders"`
			SenderRestricted       *bool              `json:"sender_restricted"`
			RequireAuthenticated   *bool              `json:"require_authenticated"`
			ApproverEmail          *string            `json:"approver_email"`
			Aliases                *[]string          `json:"aliases"`
			AliasNames             *map[string]string `json:"alias_names"`
			DefaultSender          *string            `json:"default_sender"`
			ReplyTo                *stringList        `json:"reply_to"`
			TrashRetentionDays     json.RawMessage    `json:"trash_retention_days"`
			StorageQuotaBytes      json.RawMessage    `json:"storage_quota_bytes"`
			AutoMarkReadOnDelivery *bool              `json:"auto_mark_read_on_delivery"`
			AutoTrashHours         json.RawMessage    `json:"auto_trash_after_delivery_hours"`
			DeliveryTrigger        *string            `json:"delivery_trigger"`
			AllowedRecipients      *[]string          `json:"allowed_recipients"`
			RecipientRestricted    *bool              `json:"recipient_restricted"`
			RecipientViolation     *string            `json:"recipient_violation"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if (in.Aliases != nil || in.AliasNames != nil) && !adminOnly(w, p) {
			return
		}
		// The send allow list fences what this inbox's credentials may send, so
		// an inbox-owner key must not be able to lift or widen it.
		recipientPolicy := in.AllowedRecipients != nil || in.RecipientRestricted != nil || in.RecipientViolation != nil
		if recipientPolicy && !adminOnly(w, p) {
			return
		}
		// Only account Admins can delegate draft approvals by email.
		if in.ApproverEmail != nil && !adminOnly(w, p) {
			return
		}
		var recipients *[]string
		if in.AllowedRecipients != nil {
			normalized, err := normalizeAllowedSenders(*in.AllowedRecipients)
			if err != nil {
				writeError(w, 400, strings.Replace(err.Error(), "sender", "recipient", 1))
				return
			}
			recipients = &normalized
			// allowed_recipients implies the restriction when recipient_restricted
			// is absent, as allowed_senders does for the inbound list.
			if in.RecipientRestricted == nil {
				inferred := len(normalized) > 0
				in.RecipientRestricted = &inferred
			}
		}
		if in.RecipientViolation != nil {
			switch strings.ToLower(strings.TrimSpace(*in.RecipientViolation)) {
			case model.RecipientViolationBlock, model.RecipientViolationApprove:
			default:
				writeError(w, 400, "recipient_violation must be block or approve")
				return
			}
		}
		if len(in.StorageQuotaBytes) > 0 && !adminOnly(w, p) {
			return
		}
		ctx := r.Context()
		var updated model.Inbox
		err := s.Service.Store.UpdateInboxSettings(ctx, func(settings *store.InboxSettings) error {
			if recipientPolicy {
				if err := settings.SetInboxRecipientPolicy(ctx, p.AccountID, id, recipients, in.RecipientRestricted, in.RecipientViolation); err != nil {
					return err
				}
			}
			if in.ApproverEmail != nil {
				normalized, err := normalizeApproverEmail(*in.ApproverEmail)
				if err != nil {
					return err
				}
				// A remote-draft inbox never uses an approver: its request to send
				// just places the draft in the connected Drafts folder. The field is
				// accepted for compatibility but stored empty, so switching modes
				// later cannot resurrect a stale approver and no approval email can be
				// sent by this inbox.
				authoring, err := settings.GetInboxAuthoringSettingsInternal(ctx, p.AccountID, id)
				if err != nil {
					return err
				}
				if authoring.Mode == model.AuthoringRemoteDraft {
					normalized = ""
				}
				if err := settings.SetInboxApprover(ctx, p.AccountID, id, normalized); err != nil {
					return err
				}
			}
			display := ""
			if in.DisplayName != nil {
				display = *in.DisplayName
			}
			if err := settings.UpdateInbox(ctx, p, id, display, in.Enabled); err != nil {
				return err
			}
			if in.AllowCustomFromName != nil {
				if err := settings.SetInboxAllowCustomFromName(ctx, p.AccountID, id, *in.AllowCustomFromName); err != nil {
					return err
				}
			}
			// allowed_senders implies restriction when sender_restricted is absent,
			// preserving the pre-toggle API contract for older clients.
			restricted := in.SenderRestricted
			if in.AllowedSenders != nil {
				senders, err := normalizeAllowedSenders(*in.AllowedSenders)
				if err != nil {
					return err
				}
				if err = settings.SetInboxAllowedSenders(ctx, p.AccountID, id, senders); err != nil {
					return err
				}
				if restricted == nil {
					inferred := len(senders) > 0
					restricted = &inferred
				}
			}
			if restricted != nil {
				if err := settings.SetInboxSenderRestricted(ctx, p.AccountID, id, *restricted); err != nil {
					return err
				}
			}
			if in.RequireAuthenticated != nil {
				if err := settings.SetInboxRequireAuthenticated(ctx, p.AccountID, id, *in.RequireAuthenticated); err != nil {
					return err
				}
			}
			if in.Aliases != nil || in.AliasNames != nil {
				var forms []aliasForm
				if in.Aliases != nil {
					var err error
					forms, err = normalizeAliasForms(*in.Aliases)
					if err != nil {
						return err
					}
				} else {
					// Names-only update: keep the existing alias set and apply the
					// supplied display names.
					box, gerr := settings.GetInboxInternal(ctx, p.AccountID, id)
					if gerr != nil {
						return gerr
					}
					for _, addr := range box.Aliases {
						at := strings.LastIndex(addr, "@")
						if at <= 0 {
							continue
						}
						forms = append(forms, aliasForm{
							LocalPart:   strings.ToLower(addr[:at]),
							DomainName:  strings.ToLower(addr[at+1:]),
							DisplayName: box.AliasNames[addr],
						})
					}
				}
				if in.AliasNames != nil {
					names := map[string]string{}
					for addr, name := range *in.AliasNames {
						normalized, nerr := store.NormalizeAliasDisplayName(name)
						if nerr != nil {
							return nerr
						}
						names[strings.ToLower(strings.TrimSpace(addr))] = normalized
					}
					for i := range forms {
						key := strings.ToLower(forms[i].LocalPart + "@" + forms[i].DomainName)
						if name, ok := names[key]; ok {
							forms[i].DisplayName = name
						}
					}
				}
				inputs, err := s.resolveInboxAliases(ctx, p.AccountID, forms)
				if err != nil {
					return err
				}
				if err := settings.SetInboxAliases(ctx, p, id, inputs); err != nil {
					return err
				}
			}
			if in.DefaultSender != nil {
				// Apply after aliases so a sender may reference a just-set alias.
				if err := settings.SetInboxDefaultSender(ctx, p.AccountID, id, *in.DefaultSender); err != nil {
					return err
				}
			}
			if in.ReplyTo != nil {
				if err := settings.SetInboxReplyTo(ctx, p.AccountID, id, []string(*in.ReplyTo)); err != nil {
					return err
				}
			}
			// trash_retention_days: absent leaves the override unchanged; an
			// explicit null clears it so the inbox inherits the account default; a
			// number sets the inbox override (0 keeps trash until purged by hand).
			if len(in.TrashRetentionDays) > 0 {
				var days *int
				if string(in.TrashRetentionDays) != "null" {
					var n int
					if err := json.Unmarshal(in.TrashRetentionDays, &n); err != nil {
						return errors.New("trash_retention_days must be an integer or null")
					}
					days = &n
				}
				if err := settings.SetInboxTrashRetention(ctx, p.AccountID, id, days); err != nil {
					return err
				}
			}
			// storage_quota_bytes: absent leaves the cap unchanged; an explicit
			// null clears the inbox cap (only the account quota applies); 0 means
			// explicitly unlimited for this inbox; a positive value is the cap.
			if len(in.StorageQuotaBytes) > 0 {
				var quota *int64
				if string(in.StorageQuotaBytes) != "null" {
					var n int64
					if err := json.Unmarshal(in.StorageQuotaBytes, &n); err != nil {
						return errors.New("storage_quota_bytes must be an integer or null")
					}
					quota = &n
				}
				if err := settings.SetInboxStorageQuota(ctx, p.AccountID, id, quota); err != nil {
					return err
				}
			}
			// auto_trash_after_delivery_hours: absent leaves it unchanged; an
			// explicit null disables the auto-trash sweep; a positive integer sets
			// the delay after connector delivery at which a message is trashed.
			if len(in.AutoTrashHours) > 0 {
				if string(in.AutoTrashHours) == "null" {
					if err := settings.ClearInboxAutoTrash(ctx, p.AccountID, id); err != nil {
						return err
					}
				} else {
					var n int
					if err := json.Unmarshal(in.AutoTrashHours, &n); err != nil {
						return errors.New("auto_trash_after_delivery_hours must be a positive integer or null")
					}
					if err := settings.SetInboxAutoActions(ctx, p.AccountID, id, nil, &n, nil); err != nil {
						return err
					}
				}
			}
			if in.AutoMarkReadOnDelivery != nil || in.DeliveryTrigger != nil {
				if err := settings.SetInboxAutoActions(ctx, p.AccountID, id, in.AutoMarkReadOnDelivery, nil, in.DeliveryTrigger); err != nil {
					return err
				}
			}
			var err error
			updated, err = settings.GetInboxInternal(ctx, p.AccountID, id)
			return err
		})
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, updated)
	case http.MethodDelete:
		if !adminOnly(w, p) {
			return
		}
		paths, err := s.Service.Store.PurgeInbox(r.Context(), p.AccountID, id)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		for _, path := range paths {
			s.removeDataFile(path)
		}
		w.WriteHeader(204)
	}
}

func (s *Server) apiIdentities(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		boxes, err := s.Service.Store.ListInboxes(r.Context(), p)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		items := make([]map[string]any, 0, len(boxes))
		for _, b := range boxes {
			items = append(items, map[string]any{"address": b.Address, "name": b.DisplayName, "createdAt": b.CreatedAt, "pushContentTier": 1})
		}
		writeJSON(w, 200, map[string]any{"identities": items})
	case http.MethodPost:
		var in struct {
			Name      string `json:"name"`
			LocalPart string `json:"localpart"`
			DomainID  string `json:"domain_id,omitempty"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		domainID := in.DomainID
		if domainID == "" {
			ds, err := s.Service.Store.ListDomains(r.Context(), p.AccountID)
			if err != nil {
				mapStoreError(w, err)
				return
			}
			if len(ds) == 0 {
				writeError(w, 400, "add a domain first")
				return
			}
			if len(ds) > 1 {
				writeError(w, 400, "domain_id is required when the account has multiple domains")
				return
			}
			domainID = ds[0].ID
		}
		local := strings.TrimSpace(in.LocalPart)
		if local == "" {
			local = "agent-" + strings.ToLower(strings.TrimPrefix(idgen.New("id"), "id_"))[:8]
		}
		box, err := s.Service.Store.CreateInbox(store.WithInboxLogOperation(r.Context(), "identity_create"), p.AccountID, domainID, local, in.Name)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		_, tok, err := s.Service.Store.CreateAPIKey(r.Context(), p.AccountID, "identity:"+box.Address, false, map[string]string{box.ID: "owner"})
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 201, map[string]any{"address": box.Address, "name": box.DisplayName, "pushContentTier": 1, "token": tok})
	}
}
func (s *Server) apiIdentityDelete(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	addr, err := url.PathUnescape(r.PathValue("address"))
	if err != nil {
		writeError(w, 400, "invalid address")
		return
	}
	boxes, err := s.Service.Store.ListInboxes(r.Context(), p)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	for _, b := range boxes {
		if strings.EqualFold(b.Address, addr) {
			paths, err := s.Service.Store.PurgeInbox(store.WithInboxLogOperation(r.Context(), "identity_delete"), p.AccountID, b.ID)
			if err != nil {
				mapStoreError(w, err)
				return
			}
			for _, path := range paths {
				s.removeDataFile(path)
			}
			writeJSON(w, 200, map[string]bool{"deleted": true})
			return
		}
	}
	writeError(w, 404, "not found")
}
func inboxByAddress(ctx context.Context, st *store.Store, p model.Principal, address string) (model.Inbox, error) {
	boxes, err := st.ListInboxes(ctx, p)
	if err != nil {
		return model.Inbox{}, err
	}
	for _, b := range boxes {
		if strings.EqualFold(b.Address, strings.TrimSpace(address)) {
			return b, nil
		}
	}
	return model.Inbox{}, store.ErrNotFound
}
func openAgentMessage(m model.Message) map[string]any {
	when := m.CreatedAt
	if m.ReceivedAt != nil {
		when = *m.ReceivedAt
	}
	snippet := strings.TrimSpace(m.Text)
	if len(snippet) > 240 {
		snippet = snippet[:240]
	}
	return map[string]any{"id": m.ID, "from": m.From.Address, "to": firstString(m.To), "subject": m.Subject, "date": when, "seen": m.Read, "snippet": snippet, "hasOtp": false, "source": "external", "text": m.Text, "html": htmlsanitize.Sanitize(m.HTML), "messageId": m.RFCMessageID, "threadId": m.ThreadID, "hasAttachments": m.HasAttachments}
}
func firstString(v []string) string {
	if len(v) > 0 {
		return v[0]
	}
	return ""
}

// sanitizedMessage returns a copy of the message with its HTML body passed
// through the same sanitiser the browser views use, so an API/agent consumer
// never receives unsanitised email HTML.
func sanitizedMessage(m model.Message) model.Message {
	m.HTML = htmlsanitize.Sanitize(m.HTML)
	return m
}

// sanitizedMessages maps sanitizedMessage over a message list.
func sanitizedMessages(ms []model.Message) []model.Message {
	for i := range ms {
		ms[i].HTML = htmlsanitize.Sanitize(ms[i].HTML)
	}
	return ms
}

func (s *Server) apiMessages(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("cursor") {
		writeError(w, http.StatusBadRequest, "use before with the returned next_cursor, not cursor")
		return
	}
	p := principal(r)
	unread, ok := boolQuery(w, r, "unread")
	if !ok {
		return
	}
	hasAttachment, ok := boolQuery(w, r, "has_attachment")
	if !ok {
		return
	}
	limit, ok := limitQuery(w, r)
	if !ok {
		return
	}
	spam, ok := boolQuery(w, r, "spam")
	if !ok {
		return
	}
	includeSpam, ok := boolQuery(w, r, "include_spam")
	if !ok {
		return
	}
	trashed, ok := boolQuery(w, r, "trashed")
	if !ok {
		return
	}
	f := store.MessageFilter{InboxID: r.URL.Query().Get("inbox"), ThreadID: r.URL.Query().Get("thread"), Direction: r.URL.Query().Get("direction"), From: r.URL.Query().Get("from"), To: r.URL.Query().Get("to"), Unread: unread, HasAttachment: hasAttachment, Labels: r.URL.Query()["label"], Limit: limit}
	if trashed != nil && *trashed {
		f.Trashed = true
		f.IncludeSpam = true
	}
	if spam != nil && *spam {
		f.SpamOnly = true
	} else if includeSpam != nil && *includeSpam {
		f.IncludeSpam = true
	}
	compatAddress := strings.TrimSpace(r.URL.Query().Get("address"))
	if compatAddress != "" {
		b, err := inboxByAddress(r.Context(), s.Service.Store, p, compatAddress)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		f.InboxID = b.ID
	}
	// The common listing is the unified envelope {items,next_cursor,completeness,
	// errors}, spanning the local store and, when the caller scopes to no single
	// inbox, every authorized standalone inbox via the remote index.
	folder := strings.TrimSpace(r.URL.Query().Get("folder"))
	before := strings.TrimSpace(r.URL.Query().Get("before"))
	var scopeErr error
	f.InboxID, scopeErr = s.folderInboxScope(r.Context(), p, f.InboxID, folder)
	if scopeErr != nil {
		mapMailboxError(w, scopeErr)
		return
	}
	// Label and folder selectors are independent.
	labels, problem := s.accountLabelFilter(r.Context(), p, f.InboxID, r.URL.Query())
	if problem != "" {
		writeError(w, http.StatusBadRequest, problem)
		return
	} else {
		f.Labels = labels.Names
	}
	items, cursor, failures, err := s.listMessagesUnified(r.Context(), p, f, folder, before, limit)
	if err != nil {
		mapMailboxError(w, err)
		return
	}
	if compatAddress != "" {
		out := make([]map[string]any, 0, len(items))
		for _, m := range items {
			out = append(out, openAgentMessage(m))
		}
		writeJSON(w, 200, map[string]any{"messages": out})
		return
	}
	completeness := s.listingCompleteness(r.Context(), p, f.InboxID, failures)
	writeJSON(w, 200, newEnvelope(s.messageResponses(r, items, false), cursor, completeness, failures))
}

// accountLabelFilter resolves label/label_id query parameters for the
// account-wide routes. Only additive labels are accepted.
func (s *Server) accountLabelFilter(ctx context.Context, p model.Principal, inboxID string, q url.Values) (labelFilter, string) {
	if strings.TrimSpace(inboxID) != "" {
		mb, err := s.resolveMailbox(ctx, p, inboxID)
		if err != nil {
			return labelFilter{}, "inbox not found"
		}
		return s.labelFilterFromQuery(ctx, p, mb.inbox, q)
	}
	var out labelFilter
	for _, v := range append(append([]string{}, q["label"]...), q["label_id"]...) {
		v = strings.TrimSpace(v)
		switch {
		case v == "":
		case strings.HasPrefix(v, "folder:"):
			return labelFilter{}, "folders are not labels; use folder= with inbox= instead"
		case strings.HasPrefix(v, "tag:"):
			out.Names = appendUniqueFold(out.Names, strings.TrimPrefix(v, "tag:"))
		default:
			out.Names = appendUniqueFold(out.Names, v)
		}
	}
	return out, ""
}

// listMessagesUnified returns the account-wide common message listing: local
// messages from the store plus, when no single inbox is scoped, cached remote
// messages from every authorized standalone inbox (reconciling on demand and
// recording per-inbox failures rather than failing the whole request). A scoped
// standalone inbox reads its remote index; a scoped domain inbox reads the store.

// sseDetectTick is how often an open events stream nudges remote detection. It is
// deliberately coarse: the app worker coalesces demand onto each inbox's quick
// interval, so this only bounds how quickly the stream notices it may ask. It is
// independent of the 20s keepalive.
const sseDetectTick = 15 * time.Second

// remoteFilterScanPage is the minimum raw page pulled from the remote metadata
// source while filtering in-memory, so a page dominated by non-matching rows
// still makes progress without a round-trip per row.
var remoteFilterScanPage = 50

// remoteFilterScanMaxPages bounds the on-demand scan of the remote metadata
// index while applying filters the source cannot express, so a filter that
// matches little cannot walk an unbounded index in one request. A scan that stops
// at this bound carries a continuation cursor so the caller resumes deeper rather
// than silently omitting matches; the bounds are variables only so a test can
// exercise that continuation without seeding thousands of rows.
var remoteFilterScanMaxPages = 20

// SetRemoteScanLimitsForTest overrides the remote filtered-scan page size and
// max-pages bounds, returning a restore function. It exists so a test can
// exercise deep-scan pagination deterministically; production never calls it.
func SetRemoteScanLimitsForTest(page, maxPages int) func() {
	oldPage, oldMax := remoteFilterScanPage, remoteFilterScanMaxPages
	if page > 0 {
		remoteFilterScanPage = page
	}
	if maxPages > 0 {
		remoteFilterScanMaxPages = maxPages
	}
	return func() { remoteFilterScanPage, remoteFilterScanMaxPages = oldPage, oldMax }
}

func (s *Server) listMessagesUnified(ctx context.Context, p model.Principal, f store.MessageFilter, folder, before string, limit int) ([]model.Message, string, []model.InboxFailure, error) {
	// A single-inbox scope routes wholly to that inbox's backend.
	if f.InboxID != "" {
		mb, err := s.resolveMailbox(ctx, p, f.InboxID)
		if err != nil {
			return nil, "", nil, err
		}
		if mb.routed {
			s.demandDetection(ctx, []mailboxBackend{mb})
			// A local-only filter maps to the matching remote role folder so it is
			// honored rather than ignored: trashed -> Trash, spam -> Spam,
			// direction=outbound -> Sent.
			scopeFolder, present := s.remoteFilterFolder(ctx, p.AccountID, mb.inbox.ID, folder, f)
			if !present {
				return []model.Message{}, "", nil, nil
			}
			// Apply the remaining common filters in-memory: the remote list
			// cannot express from/to/unread/has_attachment/label, so they are
			// never ignored. Trashed/spam/direction are already resolved to the
			// right folder above and are not re-applied here.
			applyFilter := f
			applyFilter.Trashed = false
			applyFilter.SpamOnly = false
			applyFilter.Direction = ""
			// A bounded scan: the remote metadata source cannot express the
			// residual filters, so a raw window of limit+1 may yield fewer than
			// limit matches. Keep pulling the next raw page (resuming from the
			// last raw item) until limit+1 matches are collected or the source is
			// exhausted — never stop at the first short filtered page, which would
			// silently hide matching mail that simply followed non-matching rows.
			limit = clampMergeLimit(limit)
			out := make([]model.Message, 0, limit+1)
			scanBefore := before
			more := false
			exhausted := false
			for page := 0; page < remoteFilterScanMaxPages; page++ {
				rawLimit := pageLookahead(limit)
				if rawLimit < remoteFilterScanPage {
					rawLimit = remoteFilterScanPage
				}
				res, rerr := s.listRemoteMessagePage(ctx, p, mb, f.ThreadID, scopeFolder, rawLimit, scanBefore)
				if rerr != nil {
					// A remote failure is reported as an unavailable inbox; the
					// caller surfaces it with the common classification (503),
					// never a misleading empty 200 or a 404.
					return nil, "", nil, rerr
				}
				visible := s.remoteThreadVisibility(ctx, p, mb, res.Items, f, scopeFolder)
				for _, v := range res.Items {
					m := remoteMessageToModel(v, &model.Folder{Path: v.FolderPath})
					if !matchMessageFilter(m, applyFilter) || (visible != nil && !visible[m.ID]) {
						continue
					}
					out = append(out, m)
					if len(out) > limit {
						break
					}
				}
				if len(out) > limit {
					out = out[:limit]
					more = true
					break
				}
				// The raw page was short, or the source could not advance: the
				// source is exhausted, so there is nothing older to scan.
				if len(res.Items) < rawLimit || res.NextCursor == "" || res.NextCursor == scanBefore {
					exhausted = true
					break
				}
				scanBefore = res.NextCursor
			}
			cursor := ""
			if more && len(out) > 0 {
				cursor = out[len(out)-1].ID
			} else if !exhausted && scanBefore != "" {
				// The scan stopped at the per-request page cap without finding a
				// match. Resume from where it stopped so a match deeper than one
				// scan window is not silently omitted; every row between the last
				// returned item and this point was examined and did not match.
				cursor = scanBefore
			}
			return out, cursor, nil, nil
		}
		// Local store path. Apply the keyset cursor and fetch one extra row when
		// the page size allows, so a full page proves there is more. The store
		// clamps to PageSizeMaxList, so at the maximum page size we fall back to
		// treating a full page as "more".
		if limit <= 0 || limit > limits.PageSizeMaxList {
			limit = limits.PageSizeDefault
		}
		// A folder filter means the same thing here as on the inbox-scoped
		// route: for a domain inbox the value is a folder id, so the query is
		// scoped to that folder instead of returning every folder's messages. An
		// already-resolved label scope wins, so it is never overwritten.
		if err := s.applyLocalFolder(ctx, p, mb.inbox.ID, folder, &f); err != nil {
			return nil, "", nil, err
		}
		f.Before = before
		f.Limit = limit
		if limit < limits.PageSizeMaxList {
			f.Limit = limit + 1
		}
		msgs, lerr := s.Service.Store.ListMessages(ctx, p, f)
		if lerr != nil {
			return nil, "", nil, normalizeMailboxStoreError(lerr)
		}
		more := false
		if len(msgs) > limit {
			msgs = msgs[:limit]
			more = true
		} else if f.Limit == limit && len(msgs) == limit {
			more = true
		}
		cursor := ""
		if more && len(msgs) > 0 {
			cursor = msgs[len(msgs)-1].ID
		}
		return sanitizedMessages(msgs), cursor, nil, nil
	}
	// Account-wide: one globally date-sorted stream across the local store and
	// every authorized remote inbox, resumed through one opaque cursor.
	cur, ok := decodeCursorOrLegacy(before)
	if !ok {
		return nil, "", nil, model.NewMailboxError(model.ErrKindInvalid, "invalid cursor", false, nil)
	}
	return s.mergeMessages(ctx, p, f, folder, cur, limit)
}
func (s *Server) apiMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Query().Get("action") != "" {
		a, err := s.Service.Store.GetMessageAction(r.Context(), principal(r), r.URL.Query().Get("action"))
		if err != nil || a.MessageID != r.PathValue("id") {
			writeError(w, 404, "not found")
			return
		}
		writeJSON(w, 200, map[string]any{"action": a})
		return
	}
	p := principal(r)
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodGet:
		m, mb, remote, err := s.resolveMessageAny(r.Context(), p, id)
		if err != nil {
			mapMailboxError(w, err)
			return
		}
		if addr := strings.TrimSpace(r.URL.Query().Get("address")); addr != "" {
			b, e := inboxByAddress(r.Context(), s.Service.Store, p, addr)
			if e != nil || b.ID != m.InboxID {
				writeError(w, 404, "not found")
				return
			}
			writeJSON(w, 200, openAgentMessage(m))
			return
		}
		if remote {
			// A remote message is served as the common read envelope; a live
			// header refresh happens through the app surface and never marks it
			// seen. The body is fetched live and parsed here (never archived) so the
			// common GET returns the same text/html a local message read does. There
			// is no offline fallback: a fetch failure is a 503 (connector
			// unreachable), never cached metadata presented as the body.
			text, html, herr := s.hydrateRemoteBody(r.Context(), p, mb, m.ID)
			if herr != nil {
				mapMailboxError(w, herr)
				return
			}
			m.Text, m.HTML = text, html
			writeJSON(w, 200, s.messageResponse(r, m))
			return
		}
		writeJSON(w, 200, s.messageResponse(r, m))
	case http.MethodPatch:
		var in struct {
			Read   *bool     `json:"read"`
			Labels *[]string `json:"labels"`
			Spam   *bool     `json:"spam"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		s.submitMessageAction(w, r, id, store.MessageActionInput{Kind: "patch", Read: in.Read, Spam: in.Spam, Labels: in.Labels}, false)
	case http.MethodDelete:
		s.submitMessageAction(w, r, id, store.MessageActionInput{Kind: "delete"}, false)
	}
}

// apiMessageRestore returns a trashed message to the mailbox.
func (s *Server) apiMessageRestore(w http.ResponseWriter, r *http.Request) {
	s.submitMessageAction(w, r, r.PathValue("id"), store.MessageActionInput{Kind: "restore"}, false)
}

// apiMessagePurge permanently erases a trashed message and unlinks its file. A
// standalone inbox's message is expunged on the remote server with a UID-targeted
// expunge. It requires Assistant or Owner (the store/app enforce this) and only
// acts on a message already in the Trash-role folder.
func (s *Server) apiMessagePurge(w http.ResponseWriter, r *http.Request) {
	s.submitMessageAction(w, r, r.PathValue("id"), store.MessageActionInput{Kind: "purge"}, false)
}

// apiInboxTrashEmpty permanently purges every trashed message in an inbox.
func (s *Server) apiInboxTrashEmpty(w http.ResponseWriter, r *http.Request) {
	s.enqueueEmptyTrash(w, r, false)
}
func (s *Server) apiSeen(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	seen := true
	var in struct {
		Address string `json:"address"`
		Seen    *bool  `json:"seen"`
	}
	if !decodeJSONOptionalLimit(w, r, &in, 64<<10) {
		return
	}
	if in.Seen != nil {
		seen = *in.Seen
	}
	m, _, err := s.resolveActionMessage(r, p, r.PathValue("id"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	if in.Address != "" {
		b, e := inboxByAddress(r.Context(), s.Service.Store, p, in.Address)
		if e != nil || b.ID != m.InboxID {
			writeError(w, 404, "not found")
			return
		}
	}
	s.submitMessageAction(w, r, m.ID, store.MessageActionInput{Kind: "patch", Read: &seen}, false)
}
func (s *Server) apiMessageAttachments(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	m, mb, remote, rerr := s.resolveMessageAny(r.Context(), p, r.PathValue("id"))
	if rerr != nil {
		mapMailboxError(w, rerr)
		return
	}
	if remote {
		path, _, err := mb.remote.FetchRemoteRaw(r.Context(), p, mb.inbox.ID, m.ID)
		if err != nil {
			mapMailboxError(w, err)
			return
		}
		defer mb.remote.CleanupRemoteRaw(path)
		parsed, err := mailparse.ParseFile(path)
		if err != nil {
			mapMailboxError(w, model.NewMailboxError(model.ErrKindUnavailable, "the remote attachments could not be parsed", true, err))
			return
		}
		items := make([]attachmentResponse, 0, len(parsed.Attachments))
		for _, att := range parsed.Attachments {
			q := url.Values{"filename": {att.Filename}, "content_type": {att.ContentType}}
			items = append(items, attachmentResponse{Attachment: model.Attachment{MessageID: m.ID, Filename: att.Filename, ContentType: att.ContentType, ContentID: att.ContentID, Size: att.Size}, DownloadURL: "/v1/messages/" + url.PathEscape(m.ID) + "/attachments/" + att.PartPath + "?" + q.Encode()})
		}
		writeJSON(w, 200, items)
		return
	}
	items, err := s.Service.Store.ListAttachments(r.Context(), p, r.PathValue("id"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	out := make([]attachmentResponse, 0, len(items))
	for _, att := range items {
		out = append(out, attachmentResponse{Attachment: att, DownloadURL: "/v1/attachments/" + url.PathEscape(att.ID)})
	}
	writeJSON(w, 200, out)
}

// DownloadURL is an authenticated relative URL, opaque to clients on every backend.
type attachmentResponse struct {
	model.Attachment
	DownloadURL string `json:"download_url"`
}

// apiMessageContent streams a message's raw RFC5322 MIME. A local message reads
// its stored raw file; a standalone message streams the body live and never
// archives it.
func (s *Server) apiMessageContent(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id := r.PathValue("id")
	if m, _, remote, rerr := s.resolveMessageAny(r.Context(), p, id); rerr == nil && !remote {
		path, perr := s.dataPath(m.RawPath)
		if perr != nil {
			writeError(w, 500, "internal error")
			return
		}
		w.Header().Set("Content-Type", "message/rfc822")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": safeRawFilename(m.RFCMessageID)}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeFile(w, r, path)
		return
	}
	m, mb, remote, rerr := s.resolveMessageAny(r.Context(), p, id)
	if rerr != nil {
		mapMailboxError(w, rerr)
		return
	}
	if remote {
		s.remoteMessageContent(w, r, p, mb, m.ID)
		return
	}
	writeError(w, 404, "not found")
}

// apiMessageAttachmentPart downloads one MIME part of a message by its part path.
// A local message resolves the part by index; a standalone message fetches the
// part live. Always a secure attachment download.
func (s *Server) apiMessageAttachmentPart(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id := r.PathValue("id")
	if !parsePartOK(r.PathValue("part")) {
		writeError(w, 400, "invalid part")
		return
	}
	m, mb, remote, rerr := s.resolveMessageAny(r.Context(), p, id)
	if rerr != nil {
		mapMailboxError(w, rerr)
		return
	}
	if !remote {
		atts, err := s.Service.Store.ListAttachments(r.Context(), p, m.ID)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		part, err := strconv.Atoi(r.PathValue("part"))
		if err == nil {
			for _, a := range atts {
				if a.PartIndex == part {
					s.streamLocalAttachment(w, r, m, a)
					return
				}
			}
		}
		writeError(w, 404, "attachment not found")
		return
	}
	if remote {
		part := parsePartPath(r.PathValue("part"))
		att, ferr := mb.remote.FetchRemoteAttachment(r.Context(), p, mb.inbox.ID, m.ID, part, r.URL.Query().Get("filename"), r.URL.Query().Get("content_type"))
		if ferr != nil {
			mapMailboxError(w, ferr)
			return
		}
		defer mb.remote.CleanupRemoteRaw(att.Path)
		name := att.Filename
		if name == "" {
			name = "attachment"
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		f, oerr := os.Open(att.Path)
		if oerr != nil {
			writeError(w, 500, "internal error")
			return
		}
		defer f.Close()
		_, _ = io.Copy(w, f)
		return
	}
	writeError(w, 404, "not found")
}

// parsePartOK reports whether a raw part path is a valid dotted numeric path.
func parsePartOK(raw string) bool { return len(parsePartPath(raw)) > 0 }

func (s *Server) apiAttachment(w http.ResponseWriter, r *http.Request) {
	a, m, err := s.Service.Store.GetAttachment(r.Context(), principal(r), r.PathValue("id"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	path, perr := s.dataPath(m.RawPath)
	if perr != nil {
		writeError(w, 500, "internal error")
		return
	}
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": a.Filename})
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := mailparse.ExtractAttachment(path, a.PartIndex, w); err != nil {
		s.Log.Error("attachment extraction", "error", err)
	}
}

func (s *Server) apiThreads(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("cursor") {
		writeError(w, http.StatusBadRequest, "use before with the returned next_cursor, not cursor")
		return
	}
	limit, ok := limitQuery(w, r)
	if !ok {
		return
	}
	p := principal(r)
	inbox := strings.TrimSpace(r.URL.Query().Get("inbox"))
	inbox, err := s.folderInboxScope(r.Context(), p, inbox, strings.TrimSpace(r.URL.Query().Get("folder")))
	if err != nil {
		mapMailboxError(w, err)
		return
	}
	labels, problem := s.accountLabelFilter(r.Context(), p, inbox, r.URL.Query())
	if problem != "" {
		writeError(w, http.StatusBadRequest, problem)
		return
	}
	filtered := len(labels.Names) > 0
	if inbox == "" {
		// Account-wide: one globally date-sorted thread stream across the local
		// store and every authorized remote inbox, resumed through one cursor.
		cur, cok := decodeCursorOrLegacy(r.URL.Query().Get("before"))
		if !cok {
			writeError(w, 400, "invalid cursor")
			return
		}
		items, cursor, failures, err := s.mergeThreads(r.Context(), p, r.URL.Query().Get("folder"), labels, cur, limit)
		if err != nil {
			mapMailboxError(w, err)
			return
		}
		writeJSON(w, 200, newEnvelope(items, cursor, s.listingCompleteness(r.Context(), p, "", failures), failures))
		return
	}
	// Both URL forms use the same single-inbox keyset and projection.
	mb, err := s.resolveMailbox(r.Context(), p, inbox)
	if err != nil {
		mapMailboxError(w, err)
		return
	}
	before := strings.TrimSpace(r.URL.Query().Get("before"))
	items := []model.Thread{}
	completeness := model.CompletenessComplete
	if mb.routed {
		s.demandDetection(r.Context(), []mailboxBackend{mb})
		if filtered {
			paths := []string{}
			if folder := strings.TrimSpace(r.URL.Query().Get("folder")); folder != "" {
				paths = append(paths, folder)
			}
			var rerr error
			items, rerr = s.labelFilteredRemoteThreads(r.Context(), p, mb, paths, labels.Names, pageLookahead(limit), before)
			if rerr != nil {
				mapMailboxError(w, rerr)
				return
			}
		} else {
			threads, rerr := mb.remote.ListRemoteThreads(r.Context(), p, mb.inbox.ID, r.URL.Query().Get("folder"), pageLookahead(limit), before)
			if rerr != nil {
				mapMailboxError(w, rerr)
				return
			}
			for _, t := range threads {
				items = append(items, model.Thread{ID: t.Key, InboxID: t.InboxID, Subject: t.Subject, MessageCount: t.MessageCount, UnreadCount: t.UnreadCount, LastMessageAt: t.LastMessageAt})
			}
		}
		completeness = s.remoteIndexCompleteness(r.Context(), p.AccountID, inbox)
	} else {
		var lerr error
		filter := store.MessageFilter{InboxID: inbox, Labels: labels.Names}
		if err := s.applyLocalFolder(r.Context(), p, inbox, strings.TrimSpace(r.URL.Query().Get("folder")), &filter); err != nil {
			mapMailboxError(w, err)
			return
		}
		items, lerr = s.Service.Store.ListThreadsFilteredBefore(r.Context(), p, filter, pageLookahead(limit), before)
		if lerr != nil {
			mapStoreError(w, lerr)
			return
		}
	}
	cursor := ""
	if len(items) > limit || (limit == limits.PageSizeMaxList && len(items) == limit) {
		items = items[:limit]
		cursor = items[len(items)-1].ID
	}
	writeJSON(w, 200, newEnvelope(items, cursor, completeness, nil))
}
func (s *Server) apiThread(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	key, inboxID, msgs, remote, err := s.resolveThreadAny(r.Context(), p, r.PathValue("id"), r.URL.Query().Get("inbox"), true)
	if err != nil {
		if isRemoteMiss(err) {
			writeError(w, 404, "thread not found")
			return
		}
		mapMailboxError(w, err)
		return
	}
	if len(msgs) == 0 {
		writeError(w, 404, "thread not found")
		return
	}
	subject := msgs[len(msgs)-1].Subject
	completeness := model.CompletenessComplete
	if len(msgs) > 200 {
		msgs = msgs[:200]
		completeness = model.CompletenessPartial
	}
	if !remote && len(msgs) == 200 {
		older, err := s.Service.Store.ListMessages(r.Context(), p, store.MessageFilter{InboxID: inboxID, ThreadID: key, Before: msgs[len(msgs)-1].ID, Limit: 1})
		if err != nil {
			mapStoreError(w, err)
			return
		}
		if len(older) > 0 {
			completeness = model.CompletenessPartial
		}
	}
	if remote && s.remoteIndexCompleteness(r.Context(), p.AccountID, inboxID) != model.CompletenessComplete {
		completeness = model.CompletenessPartial
	}
	unread := 0
	for _, m := range msgs {
		if !m.Read {
			unread++
		}
	}
	writeJSON(w, 200, map[string]any{"id": key, "inbox_id": inboxID, "subject": subject, "message_count": len(msgs), "unread_count": unread, "completeness": completeness, "messages_url": "/v1/messages?inbox=" + url.QueryEscape(inboxID) + "&thread=" + url.QueryEscape(key), "messages": s.messageResponses(r, msgs, false)})
}
func (s *Server) apiThreadMessages(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	_, _, msgs, _, err := s.resolveThreadAny(r.Context(), p, r.PathValue("id"), r.URL.Query().Get("inbox"))
	if err != nil {
		if isRemoteMiss(err) {
			writeError(w, 404, "thread not found")
			return
		}
		mapMailboxError(w, err)
		return
	}
	writeJSON(w, 200, s.messageResponses(r, msgs, false))
}
func (s *Server) apiSearch(w http.ResponseWriter, r *http.Request) {
	hasAttachment, ok := boolQuery(w, r, "has_attachment")
	if !ok {
		return
	}
	unread, ok := boolQuery(w, r, "unread")
	if !ok {
		return
	}
	limit, ok := limitQuery(w, r)
	if !ok {
		return
	}
	p := principal(r)
	q := r.URL.Query().Get("q")
	inbox := strings.TrimSpace(r.URL.Query().Get("inbox"))
	from := r.URL.Query().Get("from")
	to := r.URL.Query().Get("to")
	subject := r.URL.Query().Get("subject")
	folder := r.URL.Query().Get("folder")
	inbox, err := s.folderInboxScope(r.Context(), p, inbox, strings.TrimSpace(folder))
	if err != nil {
		mapMailboxError(w, err)
		return
	}
	var labels labelFilter
	if inbox != "" {
		mb, merr := s.resolveMailbox(r.Context(), p, inbox)
		if merr != nil {
			mapMailboxError(w, merr)
			return
		}
		var problem string
		labels, problem = s.labelFilterFromQuery(r.Context(), p, mb.inbox, r.URL.Query())
		if problem != "" {
			writeError(w, http.StatusBadRequest, problem)
			return
		}
	} else if resolved, problem := s.accountLabelFilter(r.Context(), p, "", r.URL.Query()); problem != "" {
		writeError(w, http.StatusBadRequest, problem)
		return
	} else {
		labels = resolved
	}
	cur, cok := decodeCursorOrLegacy(r.URL.Query().Get("before"))
	if !cok {
		writeError(w, 400, "invalid cursor")
		return
	}
	if r.URL.Query().Has("cursor") {
		writeError(w, 400, "use before with the returned next_cursor, not cursor")
		return
	}
	items, cursor, completeness, failures, err := s.mergeSearch(r.Context(), p, inbox, q, folder, from, to, subject, labels, unread, hasAttachment, cur, limit)
	if err != nil {
		mapMailboxError(w, err)
		return
	}
	writeJSON(w, 200, newEnvelope(s.messageResponses(r, items, false), cursor, completeness, failures))
}

// labelList returns a single-element label slice or nil.
func labelList(label string) []string {
	if strings.TrimSpace(label) == "" {
		return nil
	}
	return []string{label}
}

func (s *Server) apiLabels(w http.ResponseWriter, r *http.Request) {
	labels, err := s.Service.Store.ListLabels(r.Context(), principal(r))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, labels)
}

type stringList []string

func (x *stringList) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		if strings.TrimSpace(one) != "" {
			*x = []string{one}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*x = many
	return nil
}
func (s *Server) apiSend(w http.ResponseWriter, r *http.Request) {
	s.Service.Usage.APISendRequest()
	p := principal(r)
	var in struct {
		InboxID string `json:"inbox_id"`
		// From selects the inbox when inbox_id is omitted; Sender chooses the
		// sending identity (primary or an alias) once the inbox is known.
		From        string               `json:"from"`
		Sender      string               `json:"sender"`
		FromName    string               `json:"from_name,omitempty"`
		To          stringList           `json:"to"`
		CC          stringList           `json:"cc,omitempty"`
		BCC         stringList           `json:"bcc,omitempty"`
		ReplyTo     stringList           `json:"reply_to,omitempty"`
		Subject     string               `json:"subject"`
		Text        string               `json:"text"`
		HTML        string               `json:"html,omitempty"`
		Attachments []app.SendAttachment `json:"attachments,omitempty"`
	}
	if !decodeJSONLimit(w, r, &in, s.Service.Config.MaxMessageBytes*2) {
		return
	}
	if in.InboxID == "" && in.From != "" {
		b, err := inboxByAddress(r.Context(), s.Service.Store, p, in.From)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		in.InboxID = b.ID
	}
	if in.InboxID == "" && !p.Admin {
		for id, role := range p.MailboxRoles {
			if role == "owner" {
				if in.InboxID != "" {
					writeError(w, 400, "inbox_id or from is required for keys owning multiple inboxes")
					return
				}
				in.InboxID = id
			}
		}
	}
	if in.InboxID == "" {
		writeError(w, 400, "inbox_id or from is required")
		return
	}
	res, err := s.Service.Send(r.Context(), p, app.SendInput{InboxID: in.InboxID, FromAddress: in.Sender, FromName: in.FromName, To: []string(in.To), CC: []string(in.CC), BCC: []string(in.BCC), ReplyTo: []string(in.ReplyTo), Subject: in.Subject, Text: in.Text, HTML: in.HTML, Attachments: in.Attachments}, idemKey(r))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	s.writeSendResult(w, r, res)
}
func (s *Server) apiReply(w http.ResponseWriter, r *http.Request) {
	s.apiMessageSend(w, r, false)
}

func (s *Server) apiForward(w http.ResponseWriter, r *http.Request) {
	s.apiMessageSend(w, r, true)
}

func (s *Server) apiMessageSend(w http.ResponseWriter, r *http.Request, forward bool) {
	p := principal(r)
	m, _, _, err := s.resolveMessageAny(r.Context(), p, r.PathValue("id"))
	if err != nil {
		mapMailboxError(w, err)
		return
	}
	var in struct {
		Sender      string               `json:"sender"`
		FromName    string               `json:"from_name,omitempty"`
		To          stringList           `json:"to,omitempty"`
		CC          stringList           `json:"cc,omitempty"`
		BCC         stringList           `json:"bcc,omitempty"`
		ReplyTo     stringList           `json:"reply_to,omitempty"`
		Subject     string               `json:"subject,omitempty"`
		Text        string               `json:"text"`
		HTML        string               `json:"html,omitempty"`
		Attachments []app.SendAttachment `json:"attachments,omitempty"`
	}
	if !decodeJSONLimit(w, r, &in, s.Service.Config.MaxMessageBytes*2) {
		return
	}
	input := app.SendInput{InboxID: m.InboxID, FromAddress: in.Sender, FromName: in.FromName, To: []string(in.To), CC: []string(in.CC), BCC: []string(in.BCC), ReplyTo: []string(in.ReplyTo), Subject: in.Subject, Text: in.Text, HTML: in.HTML, Attachments: in.Attachments}
	if forward {
		input.ForwardOfMessageID = m.ID
	} else {
		input.ReplyToMessageID = m.ID
	}
	res, err := s.Service.Send(r.Context(), p, input, idemKey(r))
	if err != nil {
		if forward {
			mapMailboxError(w, err)
		} else {
			mapStoreError(w, err)
		}
		return
	}
	s.writeSendResult(w, r, res)
}

// writeSendResult keeps every outbound enqueue response and wait behavior identical.
func (s *Server) writeSendResult(w http.ResponseWriter, r *http.Request, res app.SendResult) {
	// A replay of a legacy hold returns its existing draft.
	if res.Held != nil {
		writeJSON(w, http.StatusAccepted, map[string]any{"queued": false, "held_for_approval": true, "draft": res.Held})
		return
	}
	if r.URL.Query().Get("wait") == "true" {
		dm, werr := s.Service.WaitForDelivery(r.Context(), principal(r).AccountID, res.Message.ID, 30*time.Second)
		if werr != nil {
			writeError(w, 504, werr.Error())
			return
		}
		res.Message = dm
		res.ProviderMessageID = dm.ProviderMessageID
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": res.Message.Status == "pending", "messageId": res.Message.RFCMessageID, "provider_message_id": res.ProviderMessageID, "message": s.messageResponse(r, res.Message)})
}

func (s *Server) apiDrafts(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	switch r.Method {
	case http.MethodGet:
		limit, ok := limitQuery(w, r)
		if !ok {
			return
		}
		v, err := s.Service.Store.ListDraftsPaged(r.Context(), p, r.URL.Query().Get("inbox"), r.URL.Query().Get("before"), limit)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, v)
	case http.MethodPost:
		in, ok := s.decodeDraftWrite(w, r)
		if !ok {
			return
		}
		action, err := normalizeDraftAction(in.Action)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		d := draftFromInput(in)
		v, err := s.Service.Store.CreateDraft(r.Context(), p, d)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		if len(in.Attachments) > 0 {
			if _, err = s.persistDraftAttachments(r.Context(), p, v.ID, in.Attachments); err != nil {
				mapStoreError(w, err)
				return
			}
		}
		s.writeDraftResult(w, r, p, v.ID, action, in.External, http.StatusCreated)
	}
}
func (s *Server) apiDraft(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodGet:
		v, err := s.Service.Store.GetDraft(r.Context(), p, id)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, v)
	case http.MethodPatch:
		in, ok := s.decodeDraftWrite(w, r)
		if !ok {
			return
		}
		action, err := normalizeDraftAction(in.Action)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		// A consumed draft is replayed by writeDraftResult through the idempotency
		// key; any other action, or a retry without a key, needs the draft.
		_, gerr := s.Service.Store.GetDraft(r.Context(), p, id)
		if gerr != nil && errors.Is(gerr, store.ErrNotFound) && action == "send" && idemKey(r) != "" {
			s.writeDraftResult(w, r, p, id, action, in.External, http.StatusOK)
			return
		}
		old, err := s.Service.Store.GetDraft(r.Context(), p, id)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		d := patchDraft(in, old)
		v, err := s.Service.Store.UpdateDraft(r.Context(), p, d)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		if len(in.Attachments) > 0 {
			if _, err = s.persistDraftAttachments(r.Context(), p, v.ID, in.Attachments); err != nil {
				mapStoreError(w, err)
				return
			}
		}
		s.writeDraftResult(w, r, p, v.ID, action, in.External, http.StatusOK)
	case http.MethodDelete:
		paths, err := s.Service.Store.DeleteDraftCascade(r.Context(), p, id)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		for _, path := range paths {
			s.removeDataFile(path)
		}
		w.WriteHeader(204)
	}
}

// writeDraftResult performs the action selected by a draft write and writes the
// response. "draft" returns the saved draft, "request-send" submits it for
// approval (Assistant) and "send" sends it now (Owner).
func (s *Server) writeDraftResult(w http.ResponseWriter, r *http.Request, p model.Principal, draftID, action string, external bool, okStatus int) {
	switch action {
	case "send":
		// A retry of a send whose draft was already consumed replays through the
		// idempotency key, so a missing draft is not an error on its own.
		d, derr := s.Service.Store.GetDraft(r.Context(), p, draftID)
		if derr != nil && !errors.Is(derr, store.ErrNotFound) {
			mapStoreError(w, derr)
			return
		}
		in := app.SendInput{InboxID: d.InboxID, FromAddress: d.FromAddress, FromName: d.FromName, ReplyToMessageID: d.ReplyToMessageID, To: d.To, CC: d.CC, BCC: d.BCC, ReplyTo: d.ReplyTo, Subject: d.Subject, Text: d.Text, HTML: d.HTML}
		res, err := s.Service.SendDraft(r.Context(), p, draftID, in, idemKey(r))
		if err != nil {
			mapStoreError(w, err)
			return
		}
		s.writeSendResult(w, r, res)
	case "request-send":
		d, err := s.Service.RequestSend(r.Context(), p, draftID, external)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, okStatus, d)
	default:
		d, err := s.Service.Store.GetDraft(r.Context(), p, draftID)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, okStatus, d)
	}
}

// apiDraftSend sends a draft: it copies the draft's fields and attachments into
// a new pending outbound message, then deletes the draft. Requires owner. An
// optional body may override the stored fields and append attachments before
// sending, so an owner can edit and send in one request.
func (s *Server) apiDraftSend(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id := r.PathValue("id")
	in, ok := s.decodeDraftWrite(w, r)
	if !ok {
		return
	}
	d, err := s.Service.Store.GetDraft(r.Context(), p, id)
	// A retry of an already-consumed draft reaches the idempotency replay inside
	// SendDraft, which enforces ownership on the replayed message's inbox.
	missing := errors.Is(err, store.ErrNotFound)
	if err != nil && !missing {
		mapStoreError(w, err)
		return
	}
	if missing && idemKey(r) == "" {
		mapStoreError(w, store.ErrNotFound)
		return
	}
	if !missing && !p.CanOwn(d.InboxID) {
		mapStoreError(w, store.ErrForbidden)
		return
	}
	if !missing && (in.To != nil || in.CC != nil || in.BCC != nil || in.ReplyTo != nil || in.Subject != nil || in.Text != nil || in.HTML != nil || in.FromAddress != "" || in.Sender != "" || in.FromName != nil) {
		if _, err = s.Service.Store.UpdateDraft(r.Context(), p, patchDraft(in, d)); err != nil {
			mapStoreError(w, err)
			return
		}
	}
	if !missing && len(in.Attachments) > 0 {
		if _, err = s.persistDraftAttachments(r.Context(), p, id, in.Attachments); err != nil {
			mapStoreError(w, err)
			return
		}
	}
	s.writeDraftResult(w, r, p, id, "send", false, http.StatusOK)
}

// maxFeedbackBytes bounds agent/human feedback stored against a send request.
const maxFeedbackBytes = 4096

// apiDraftRequestSend records an assistant's request that a draft be authorized
// and sent. The draft is frozen until the request is decided or cancelled.
func (s *Server) apiDraftRequestSend(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	in, ok := s.decodeDraftWrite(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	d, err := s.Service.Store.GetDraft(r.Context(), p, id)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	// Optional body overrides and attachments are applied before freezing, so an
	// assistant can edit and submit in one request.
	if in.To != nil || in.CC != nil || in.BCC != nil || in.ReplyTo != nil || in.Subject != nil || in.Text != nil || in.HTML != nil || in.FromAddress != "" || in.Sender != "" || in.FromName != nil {
		if _, err = s.Service.Store.UpdateDraft(r.Context(), p, patchDraft(in, d)); err != nil {
			mapStoreError(w, err)
			return
		}
	}
	if len(in.Attachments) > 0 {
		if _, err = s.persistDraftAttachments(r.Context(), p, id, in.Attachments); err != nil {
			mapStoreError(w, err)
			return
		}
	}
	d, err = s.Service.RequestSend(r.Context(), p, id, in.External)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, d)
}

// apiDraftCancelSendRequest withdraws an outstanding request and unfreezes the
// draft.
func (s *Server) apiDraftCancelSendRequest(w http.ResponseWriter, r *http.Request) {
	d, err := s.Service.CancelSendRequest(r.Context(), principal(r), r.PathValue("id"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, d)
}

// apiDraftApprove authorizes a pending request and enqueues the frozen draft
// through the existing send flow. Requires owner.
func (s *Server) apiDraftApprove(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	var in struct {
		Feedback string `json:"feedback"`
	}
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, &in) {
			return
		}
	}
	if len(in.Feedback) > maxFeedbackBytes {
		writeError(w, 400, "feedback is too long")
		return
	}
	res, err := s.Service.ApproveDraft(r.Context(), p, r.PathValue("id"), in.Feedback, model.DecisionMethodAPI, idemKey(r))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	s.writeSendResult(w, r, res)
}

// apiDraftReject rejects a pending request with optional feedback. Requires
// owner.
func (s *Server) apiDraftReject(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Feedback string `json:"feedback"`
	}
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, &in) {
			return
		}
	}
	if len(in.Feedback) > maxFeedbackBytes {
		writeError(w, 400, "feedback is too long")
		return
	}
	d, err := s.Service.RejectDraft(r.Context(), principal(r), r.PathValue("id"), in.Feedback, model.DecisionMethodAPI)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, d)
}

// apiDraftSendRequest returns the most recent send request for a draft. It
// works after the draft has been consumed by an approved send.
func (s *Server) apiDraftSendRequest(w http.ResponseWriter, r *http.Request) {
	sr, err := s.Service.Store.GetSendRequestByDraft(r.Context(), principal(r), r.PathValue("id"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, sr)
}

// apiSendRequests lists send requests, optionally scoped to an inbox or to
// outstanding requests only.
func (s *Server) apiSendRequests(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	activeOnly := r.URL.Query().Get("active") == "true"
	limit, ok := limitQuery(w, r)
	if !ok {
		return
	}
	v, err := s.Service.Store.ListSendRequests(r.Context(), p, r.URL.Query().Get("inbox"), activeOnly, limit)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, v)
}

// apiDraftAttachments uploads (POST) or lists (GET) a draft's attachments.
func (s *Server) apiDraftAttachments(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodGet:
		v, err := s.Service.Store.ListDraftAttachments(r.Context(), p, id)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, v)
	case http.MethodPost:
		// Bound the request body before multipart parsing: ParseMultipartForm
		// spills oversized parts to temp files, so without a cap an
		// authenticated caller could exhaust disk before the per-attachment
		// size check runs. The ceiling allows the configured message size plus
		// multipart overhead.
		r.Body = http.MaxBytesReader(w, r.Body, s.Service.Config.MaxMessageBytes*2+1<<20)
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			writeError(w, 400, "invalid multipart form")
			return
		}
		atts, err := s.formAttachments(r)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		if len(atts) == 0 {
			writeError(w, 400, "no attachments provided")
			return
		}
		out, err := s.persistDraftAttachments(r.Context(), p, id, atts)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 201, out)
	}
}

// apiDraftAttachmentContent downloads a single draft attachment's bytes,
// mirroring the message attachment download headers.
func (s *Server) apiDraftAttachmentContent(w http.ResponseWriter, r *http.Request) {
	a, err := s.Service.Store.GetDraftAttachment(r.Context(), principal(r), r.PathValue("id"), r.PathValue("attId"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	path, perr := s.dataPath(a.RawPath)
	if perr != nil {
		writeError(w, 404, "not found")
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		writeError(w, 404, "not found")
		return
	}
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": a.Filename})
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

// apiDraftAttachment deletes a single draft attachment.
func (s *Server) apiDraftAttachment(w http.ResponseWriter, r *http.Request) {
	raw, err := s.Service.Store.DeleteDraftAttachment(r.Context(), principal(r), r.PathValue("id"), r.PathValue("attId"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	if raw != "" {
		s.removeDataFile(raw)
	}
	w.WriteHeader(204)
}

func (s *Server) apiOutbox(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	limit, ok := limitQuery(w, r)
	if !ok {
		return
	}
	v, err := s.Service.Store.ListOutbox(r.Context(), p, r.URL.Query().Get("inbox"), limit)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, s.messageResponses(r, v, false))
}

func (s *Server) apiOutboxRetry(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	confirmed := r.URL.Query().Get("confirm_duplicate_risk") == "true"
	if _, err := s.Service.Store.RequeueFailedConfirmed(r.Context(), p, r.PathValue("id"), confirmed); err != nil {
		mapStoreError(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) apiOutboxDelete(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	_, ev, err := s.Service.Store.DeleteOutboxMessage(r.Context(), p, r.PathValue("id"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	if ev != nil {
		s.logEvent(*ev)
		s.Service.Hub.Publish(*ev)
	}
	w.WriteHeader(204)
}

// eventsCursor parses the ?after= cursor for the list and stream endpoints.
// An absent cursor means "from the beginning" (0); a present one must be a
// well-formed evt_ cursor, so a typo fails fast with 400 instead of silently
// replaying the account's entire event history.
func eventsCursor(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("after"))
	if raw == "" {
		return 0, true
	}
	n, ok := store.ParseCursorStrict(raw)
	if !ok {
		writeError(w, 400, "invalid after: must be an evt_ cursor")
		return 0, false
	}
	return n, true
}

// streamCursor resolves an SSE stream's resume position. An explicit ?after=
// wins; otherwise the standard Last-Event-ID header a reconnecting EventSource
// sends is honored (so a native reconnect resumes without replaying history);
// failing both, a zero-position default is used, except that a UI stream seeds
// from the account's current head so a first connect does not replay history.
func (s *Server) streamCursor(w http.ResponseWriter, r *http.Request, accountID string, seedHead bool) (int64, bool) {
	if raw := strings.TrimSpace(r.URL.Query().Get("after")); raw != "" {
		n, ok := store.ParseCursorStrict(raw)
		if !ok {
			writeError(w, 400, "invalid after: must be an evt_ cursor")
			return 0, false
		}
		return n, true
	}
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		n, ok := store.ParseCursorStrict(raw)
		if !ok {
			writeError(w, 400, "invalid last event id: must be an evt_ cursor")
			return 0, false
		}
		return n, true
	}
	if seedHead {
		head, err := s.Service.Store.LatestEventID(r.Context(), accountID)
		if err != nil {
			mapStoreError(w, err)
			return 0, false
		}
		return head, true
	}
	return 0, true
}

func (s *Server) apiEvents(w http.ResponseWriter, r *http.Request) {
	after, ok := eventsCursor(w, r)
	if !ok {
		return
	}
	limit, ok := limitQuery(w, r)
	if !ok {
		return
	}
	// A client polling for events is active demand: drive an on-demand remote
	// detection pass for the scoped inbox (or every authorized standalone inbox)
	// so a new arrival is durably recorded before this read. Detection never
	// mutates read state.
	s.demandEventDetection(r)
	v, err := s.Service.Store.ListEvents(r.Context(), principal(r), after, r.URL.Query().Get("inbox"), limit)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, v)
}

// demandEventDetection drives an on-demand remote detection pass for the inboxes
// an event read/wait/stream is scoped to (or every authorized standalone inbox for
// an account-wide read). It is the demand side of demand-based fan-out and is a
// no-op when no detection surface is installed.
func (s *Server) demandEventDetection(r *http.Request) {
	s.demandEventDetectionCtx(r.Context(), r)
}

// demandEventDetectionCtx drives detection with an explicit context so a stream
// can run it in the background under its own timeout without blocking the
// response.
func (s *Server) demandEventDetectionCtx(ctx context.Context, r *http.Request) {
	if s.Service.RemoteDetection == nil {
		return
	}
	p := principal(r)
	if inbox := strings.TrimSpace(r.URL.Query().Get("inbox")); inbox != "" {
		mb, err := s.resolveMailbox(ctx, p, inbox)
		if err != nil {
			return
		}
		s.demandDetection(ctx, []mailboxBackend{mb})
		return
	}
	boxes, err := s.readableInboxes(ctx, p)
	if err != nil {
		return
	}
	s.demandDetection(ctx, boxes)
}
func (s *Server) waitEvents(r *http.Request, after int64, inbox string, timeout time.Duration) ([]model.Event, error) {
	p := principal(r)
	// Subscribe before the first query so an event published between the query
	// and the subscription cannot be missed: the subscription captures it and
	// the loop re-queries, while a query result already available returns
	// immediately.
	_, ch, cancel := s.Service.Hub.Subscribe(16)
	defer cancel()
	items, err := s.Service.Store.ListEvents(r.Context(), p, after, inbox, 100)
	if err != nil || len(items) > 0 {
		return items, err
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		select {
		case <-ch:
			items, err = s.Service.Store.ListEvents(r.Context(), p, after, inbox, 100)
			if err != nil || len(items) > 0 {
				return items, err
			}
		case <-t.C:
			return []model.Event{}, nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
}
func (s *Server) apiEventsWait(w http.ResponseWriter, r *http.Request) {
	sec, ok := intQuery(w, r, "timeout", 60)
	if !ok {
		return
	}
	if sec < 1 {
		sec = 1
	}
	if sec > 60 {
		sec = 60
	}
	p := principal(r)
	waitKey := credentialKey(p)
	if !s.waitLimiter.acquire(waitKey) {
		writeError(w, 429, "too many concurrent waits")
		return
	}
	defer s.waitLimiter.release(waitKey)
	// Active demand: detect remote arrivals for the scoped inbox (or all
	// authorized standalone inboxes) before draining, without mutating read state.
	s.demandEventDetection(r)
	// With no cursor, wait for events after the current head so the call blocks
	// for new events instead of replaying history. An explicit cursor keeps the
	// documented drain semantics (return anything already after it).
	rawAfter := strings.TrimSpace(r.URL.Query().Get("after"))
	var after int64
	if rawAfter == "" {
		head, err := s.Service.Store.LatestEventID(r.Context(), p.AccountID)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		after = head
	} else {
		parsed, ok := store.ParseCursorStrict(rawAfter)
		if !ok {
			writeError(w, 400, "invalid after: must be an evt_ cursor")
			return
		}
		after = parsed
	}
	v, err := s.waitEvents(r, after, r.URL.Query().Get("inbox"), time.Duration(sec)*time.Second)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, v)
}

// eventMessage maps a durable event type to the human-readable phrase used in
// logs, so an operator reading the stream sees what happened rather than a
// namespaced wire type. The type string itself is never changed: it is a public
// contract that SSE clients filter on.
func eventMessage(ev model.Event) string {
	switch ev.Type {
	case model.EventMessageStateChanged:
		if read, ok := ev.Payload["read"].(bool); ok {
			if read {
				return "message marked read"
			}
			return "message marked unread"
		}
		return "message state changed"
	case model.EventMessageTrashed:
		return "message moved to trash"
	case model.EventMessageRestored:
		return "message restored"
	case model.EventMessagePurged:
		return "message purged"
	case model.EventMessageFolderChanged:
		return "message moved"
	case model.EventMessageLabelsChanged:
		return "message labels changed"
	case model.EventMessageSpamChanged:
		return "message spam state changed"
	}
	return "event published"
}

// logEvent records a durable event. message.state_changed is written at debug
// level: marking mail read is the highest-volume, lowest-information event in
// the system (every message opened emits one), so it is kept out of the default
// stream while remaining available for cursor correlation when debugging.
func (s *Server) logEvent(ev model.Event) {
	msg := eventMessage(ev)
	level := slog.LevelInfo
	if ev.Type == model.EventMessageStateChanged {
		level = slog.LevelDebug
	}
	s.Log.Log(context.Background(), level, msg, "type", ev.Type, "cursor", ev.Cursor, "entity_id", ev.EntityID, "inbox_id", ev.InboxID)
}

// publishStateEvent logs and fans out a durable event to live subscribers. A nil
// event (a no-op transition) is ignored.
func (s *Server) publishStateEvent(ev *model.Event) {
	if ev == nil {
		return
	}
	s.logEvent(*ev)
	s.Service.Hub.Publish(*ev)
}

func (s *Server) apiEventsStream(w http.ResponseWriter, r *http.Request) {
	// The API stream carries durable events only; transient notifications are a
	// web-UI concern.
	s.eventsStream(w, r, false, false)
}

// uiEventsStream is the session-authenticated SSE stream the human UI uses for
// live counts and lists. It shares the API stream's framing, scoping and
// lifecycle, but seeds from the current event head on a fresh connect (no
// cursor) so a first page load does not replay the account's event history, and
// forwards transient notifications (e.g. mx.health_changed) as well.
func (s *Server) uiEventsStream(w http.ResponseWriter, r *http.Request) {
	s.eventsStream(w, r, true, true)
}

func (s *Server) eventsStream(w http.ResponseWriter, r *http.Request, seedHead, withTransient bool) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "streaming unavailable")
		return
	}
	p := principal(r)
	// Revoking, rotating, or rescoping the credential cancels this stream.
	streamKey := credentialKey(p)
	if !s.streamLimiter.acquire(streamKey) {
		writeError(w, 429, "too many concurrent streams")
		return
	}
	defer s.streamLimiter.release(streamKey)
	scopeCtx, unregister := s.Service.Hub.RegisterScope(p.Scopes()...)
	defer unregister()
	ctx, cancelCtx := context.WithCancel(r.Context())
	defer cancelCtx()
	stop := context.AfterFunc(scopeCtx, cancelCtx)
	defer stop()
	after, ok := s.streamCursor(w, r, p.AccountID, seedHead)
	if !ok {
		return
	}
	inbox := r.URL.Query().Get("inbox")
	// Active demand: while a client is connected, drive on-demand remote detection
	// on a bounded, non-blocking cadence so a new arrival is detected without
	// waiting for the keepalive. Detection runs in the background with its own
	// timeout, so a slow or unreachable remote inbox never blocks this SSE
	// response or another tenant's stream.
	var detecting int32
	detect := func() {
		if !atomic.CompareAndSwapInt32(&detecting, 0, 1) {
			return
		}
		go func() {
			defer atomic.StoreInt32(&detecting, 0)
			dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
			defer dcancel()
			s.demandEventDetectionCtx(dctx, r)
		}()
	}
	detect()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	_, ch, cancelSub := s.Service.Hub.Subscribe(32)
	defer cancelSub()
	bw := bufio.NewWriter(w)
	// Flush an initial comment so clients know the stream is established.
	fmt.Fprint(bw, ": connected\n\n")
	_ = bw.Flush()
	fl.Flush()
	send := func(e model.Event) error {
		b, _ := json.Marshal(e)
		// A transient event (e.g. the mx.health_changed ping) must not emit an
		// id: line — that would reset the client's last-event-id — and must not
		// move the durable replay cursor.
		var err error
		if e.Transient {
			_, err = fmt.Fprintf(bw, "event: %s\ndata: %s\n\n", e.Type, b)
		} else {
			_, err = fmt.Fprintf(bw, "id: %s\nevent: %s\ndata: %s\n\n", e.Cursor, e.Type, b)
		}
		if err != nil {
			return err
		}
		if err := bw.Flush(); err != nil {
			return err
		}
		fl.Flush()
		if !e.Transient && e.ID > 0 {
			after = e.ID
		}
		return nil
	}
	// Ongoing active detection: a bounded tick independent of the keepalive. The
	// tick only nudges detection; the per-inbox cadence guard (the app worker's
	// DetectInbox gate) coalesces it onto the inbox's quick interval, so client
	// presence cannot outpace the worker's own poll and several tabs share one
	// schedule. It is bounded so it never blocks the stream.
	detectTick := time.NewTicker(sseDetectTick)
	defer detectTick.Stop()
	for {
		items, err := s.Service.Store.ListEvents(ctx, p, after, inbox, 500)
		if err != nil {
			return
		}
		for _, e := range items {
			if send(e) != nil {
				return
			}
		}
		select {
		case e := <-ch:
			// A transient event is delivered directly, but only on the UI
			// stream; a durable one just wakes the loop so it is read from the
			// store in id order, which keeps replay and live delivery consistent.
			if withTransient && e.Transient && e.AccountID == p.AccountID &&
				(e.InboxID != "" && p.CanRead(e.InboxID) || e.InboxID == "" && p.Admin) &&
				(inbox == "" || e.InboxID == inbox) {
				if send(e) != nil {
					return
				}
			}
			continue
		case <-time.After(20 * time.Second):
			fmt.Fprint(bw, ": keepalive\n\n")
			_ = bw.Flush()
			fl.Flush()
		case <-detectTick.C:
			detect()
		case <-ctx.Done():
			return
		}
	}
}
func (s *Server) apiMessagesWait(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	waitKey := credentialKey(p)
	if !s.waitLimiter.acquire(waitKey) {
		writeError(w, 429, "too many concurrent waits")
		return
	}
	defer s.waitLimiter.release(waitKey)
	q := r.URL.Query()
	rawAfter := strings.TrimSpace(q.Get("after"))
	inboxID := q.Get("inbox")
	timeoutSec, ok := intQuery(w, r, "timeout", 60)
	if !ok {
		return
	}
	fromContains := ""
	subjectContains := ""
	compat := false
	includeSpam := false
	if b, ok := boolQuery(w, r, "include_spam"); !ok {
		return
	} else if b != nil {
		includeSpam = *b
	}
	if r.Method == http.MethodPost {
		var in struct {
			After           string `json:"after"`
			Inbox           string `json:"inbox"`
			Timeout         int    `json:"timeout"`
			Address         string `json:"address"`
			FromContains    string `json:"fromContains"`
			SubjectContains string `json:"subjectContains"`
			TimeoutSec      int    `json:"timeoutSec"`
			IncludeSpam     *bool  `json:"include_spam"`
		}
		if !decodeJSONOptionalLimit(w, r, &in, 64<<10) {
			return
		}
		if in.After != "" {
			rawAfter = strings.TrimSpace(in.After)
		}
		if in.Inbox != "" {
			inboxID = in.Inbox
		}
		if in.Timeout > 0 {
			timeoutSec = in.Timeout
		}
		if in.Address != "" {
			b, err := inboxByAddress(r.Context(), s.Service.Store, p, in.Address)
			if err != nil {
				mapStoreError(w, err)
				return
			}
			inboxID = b.ID
			compat = true
		}
		fromContains = strings.ToLower(in.FromContains)
		subjectContains = strings.ToLower(in.SubjectContains)
		if in.IncludeSpam != nil {
			includeSpam = *in.IncludeSpam
		}
		if in.TimeoutSec > 0 {
			timeoutSec = in.TimeoutSec
			compat = true
		}
	}
	// Resolve the cursor. An explicit cursor drains from there. With none, the
	// native path waits for genuinely new mail (seed from the current head)
	// rather than replaying history, while the openagent.email compatibility
	// path scans what is already stored so it can return an
	// already-received matching message. A malformed cursor is rejected rather
	// than silently treated as zero.
	var after int64
	switch {
	case rawAfter != "":
		parsed, ok := store.ParseCursorStrict(rawAfter)
		if !ok {
			writeError(w, 400, "invalid after: must be an evt_ cursor")
			return
		}
		after = parsed
	case compat:
		after = 0
	default:
		head, err := s.Service.Store.LatestEventID(r.Context(), p.AccountID)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		after = head
	}
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	if timeoutSec > 600 {
		timeoutSec = 600
	}
	// Active demand: detect remote arrivals for the scoped inbox (or every
	// authorized standalone inbox) before waiting, without mutating read state.
	rq := r.Clone(r.Context())
	if u := rq.URL.Query(); inboxID != "" {
		u.Set("inbox", inboxID)
	}
	s.demandEventDetection(rq)
	deadline := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer deadline.Stop()
	_, ch, cancel := s.Service.Hub.Subscribe(16)
	defer cancel()
	for {
		eventsList, err := s.Service.Store.ListEvents(r.Context(), p, after, inboxID, 100)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		for _, e := range eventsList {
			if e.ID > after {
				after = e.ID
			}
			if e.Type != "message.received" {
				continue
			}
			m, err := s.Service.Store.GetMessage(r.Context(), p, e.EntityID)
			if err != nil {
				continue
			}
			// Default message waits skip Spam (progressing the cursor) so an
			// automated consumer is not fed quarantine. An explicit
			// include_spam=true opts in.
			if m.Spam && !includeSpam {
				continue
			}
			if fromContains != "" && !strings.Contains(strings.ToLower(m.From.Address), fromContains) {
				continue
			}
			if subjectContains != "" && !strings.Contains(strings.ToLower(m.Subject), subjectContains) {
				continue
			}
			if compat {
				writeJSON(w, 200, openAgentMessage(m))
			} else {
				writeJSON(w, 200, s.messageResponse(r, m))
			}
			return
		}
		select {
		case <-ch:
			continue
		case <-deadline.C:
			if compat {
				writeError(w, 408, "timeout")
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) apiDomains(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		v, err := s.Service.Store.ListDomains(r.Context(), p.AccountID)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, v)
	case http.MethodPost:
		var in struct {
			Name             string `json:"name"`
			InheritReceiving *bool  `json:"inherit_receiving"`
			InheritSending   *bool  `json:"inherit_sending"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		opts := store.DomainCreateOptions{}
		if in.InheritReceiving != nil {
			opts.DisableReceiving = !*in.InheritReceiving
		}
		if in.InheritSending != nil {
			opts.DisableSending = !*in.InheritSending
		}
		v, err := s.Service.Store.CreateDomainWithOptions(r.Context(), p.AccountID, in.Name, opts)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		if _, err := s.Service.EnsureDomainDKIMKey(r.Context(), p.AccountID, v.ID); err != nil {
			// Not fatal: the startup backfill retries a missing key.
			s.Log.Warn("could not generate DKIM key for new domain", "domain_id", v.ID, "error", err)
		}
		writeJSON(w, 201, v)
	}
}
func (s *Server) apiDomain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && s.Service.MXRuntime != nil {
		defer s.Service.MXRuntime.Wake()
	}
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodPatch:
		var in struct {
			CatchAllInboxID  *string `json:"catch_all_inbox_id"`
			InheritReceiving *bool   `json:"inherit_receiving"`
			InheritSending   *bool   `json:"inherit_sending"`
			// ParentDomainID links the domain to an ancestor added after it (a
			// non-empty domain id) or unlinks it (an empty string). Omission
			// leaves the current parent unchanged.
			ParentDomainID *string `json:"parent_domain_id"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if in.ParentDomainID != nil {
			if err := s.Service.Store.SetDomainParent(r.Context(), p.AccountID, id, *in.ParentDomainID); err != nil {
				mapStoreError(w, err)
				return
			}
		}
		if in.CatchAllInboxID != nil {
			if err := s.Service.Store.SetDomainCatchAll(r.Context(), p.AccountID, id, *in.CatchAllInboxID); err != nil {
				mapStoreError(w, err)
				return
			}
		}
		if in.InheritReceiving != nil || in.InheritSending != nil {
			d, err := s.Service.Store.GetDomain(r.Context(), p.AccountID, id)
			if err != nil {
				mapStoreError(w, err)
				return
			}
			recv, send := d.InheritReceiving, d.InheritSending
			if in.InheritReceiving != nil {
				recv = *in.InheritReceiving
			}
			if in.InheritSending != nil {
				send = *in.InheritSending
			}
			if err := s.Service.Store.SetDomainInheritance(r.Context(), p.AccountID, id, recv, send); err != nil {
				mapStoreError(w, err)
				return
			}
		}
		writeJSON(w, 200, map[string]bool{"updated": true})
	case http.MethodDelete:
		paths, err := s.Service.Store.PurgeDomain(r.Context(), p.AccountID, id)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		for _, path := range paths {
			s.removeDataFile(path)
		}
		w.WriteHeader(204)
	}
}
func (s *Server) apiKeys(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		v, err := s.Service.Store.ListAPIKeys(r.Context(), p.AccountID)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 200, v)
	case http.MethodPost:
		var in struct {
			Name      string            `json:"name"`
			Admin     bool              `json:"admin"`
			Mailboxes map[string]string `json:"mailboxes"`
			// DomainSend names inboxes (a domain's catch-all) that hold the
			// domain-wide sending grant, so a key may send as any address on the
			// domain. Setting the grant forces Owner on that binding.
			DomainSend []string `json:"domain_send,omitempty"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		grant := map[string]bool{}
		for _, inboxID := range in.DomainSend {
			grant[inboxID] = true
		}
		var opt []map[string]bool
		if len(grant) > 0 {
			opt = []map[string]bool{grant}
		}
		k, plain, err := s.Service.Store.CreateAPIKey(r.Context(), p.AccountID, in.Name, in.Admin, in.Mailboxes, opt...)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		writeJSON(w, 201, map[string]any{"key": k, "token": plain})
	}
}
func (s *Server) apiKey(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	if err := s.Service.Store.RevokeAPIKey(r.Context(), p.AccountID, r.PathValue("id")); err != nil {
		mapStoreError(w, err)
		return
	}
	s.Service.Hub.CancelScope("key:" + r.PathValue("id"))
	s.Service.Store.DeleteKeySessionsForClient(r.Context(), r.PathValue("id"))
	w.WriteHeader(204)
}

func (s *Server) apiClients(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	keys, err := s.Service.Store.ListAPIKeys(r.Context(), p.AccountID)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	hermes, err := s.Service.Store.ListHermesConnections(r.Context(), p.AccountID)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	webhooks, err := s.Service.Store.ListWebhookClients(r.Context(), p.AccountID)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_keys": keys, "hermes": hermes, "webhooks": webhooks})
}

type webhookCreateRequest struct {
	InboxID      string `json:"inbox_id"`
	Name         string `json:"name"`
	URL          string `json:"url"`
	Mode         string `json:"mode"`
	Auth         string `json:"auth"`
	BearerSecret string `json:"bearer_secret"`
}

func (s *Server) apiWebhookClients(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	if r.Method == http.MethodGet {
		v, err := s.Service.Store.ListWebhookClients(r.Context(), p.AccountID)
		if err != nil {
			mapStoreError(w, err)
			return
		}
		for i := range v {
			v[i].SecretEncrypted = ""
		}
		writeJSON(w, 200, v)
		return
	}
	var in webhookCreateRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := validateWebhookConfig(in.URL, in.Mode, in.Auth); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := validateWebhookBearerSecret(in.Auth, in.BearerSecret); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	secret, err := webhookSecret(in.BearerSecret)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "webhook client creation failed"})
		return
	}
	encrypted, err := s.Service.EncryptSecretAAD(app.WebhookSecretAAD(p.AccountID, in.InboxID), []byte(secret))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "webhook client creation failed"})
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "Webhook"
	}
	c, err := s.Service.Store.CreateWebhookClient(r.Context(), p.AccountID, in.InboxID, name, strings.TrimSpace(in.URL), in.Mode, in.Auth, encrypted)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	c.SecretEncrypted = ""
	writeJSON(w, http.StatusCreated, map[string]any{"client": c, "secret": secret})
}

func (s *Server) apiWebhookClient(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	id := r.PathValue("id")
	if r.Method == http.MethodDelete {
		if err := s.Service.Store.DeleteWebhookClient(r.Context(), p.AccountID, id); err != nil {
			mapStoreError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var in webhookCreateRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := validateWebhookConfig(in.URL, in.Mode, in.Auth); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := validateWebhookBearerSecret(in.Auth, in.BearerSecret); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hook, err := s.Service.Store.GetWebhookClient(r.Context(), p.AccountID, id)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	encrypted := ""
	if in.BearerSecret != "" {
		var err error
		encrypted, err = s.Service.EncryptSecretAAD(app.WebhookSecretAAD(hook.AccountID, hook.InboxID), []byte(in.BearerSecret))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "webhook client update failed"})
			return
		}
	}
	if err := s.Service.Store.UpdateWebhookClientWithSecret(r.Context(), p.AccountID, id, strings.TrimSpace(in.Name), strings.TrimSpace(in.URL), in.Mode, in.Auth, encrypted); err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) apiWebhookRotate(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	hook, err := s.Service.Store.GetWebhookClient(r.Context(), p.AccountID, r.PathValue("id"))
	if err != nil {
		mapStoreError(w, err)
		return
	}
	secret, err := auth.RandomToken(32)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "secret rotation failed"})
		return
	}
	encrypted, err := s.Service.EncryptSecretAAD(app.WebhookSecretAAD(hook.AccountID, hook.InboxID), []byte(secret))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "secret rotation failed"})
		return
	}
	if err = s.Service.Store.RotateWebhookSecret(r.Context(), p.AccountID, r.PathValue("id"), encrypted); err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"secret": secret})
}

func (s *Server) apiWebhookEnable(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := s.Service.Store.SetWebhookEnabled(r.Context(), p.AccountID, r.PathValue("id"), in.Enabled); err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"enabled": in.Enabled})
}

func webhookSecret(supplied string) (string, error) {
	if supplied != "" {
		return supplied, nil
	}
	return auth.RandomToken(32)
}

func validateWebhookBearerSecret(authMode, secret string) error {
	if secret == "" {
		return nil
	}
	if authMode != "bearer" {
		return fmt.Errorf("bearer_secret requires bearer authentication")
	}
	// RFC 6750 b64token: header-safe token characters followed by optional padding.
	padding := false
	for i := 0; i < len(secret); i++ {
		c := secret[i]
		if c == '=' && i > 0 {
			padding = true
			continue
		}
		if padding || !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~+/", rune(c))) {
			return fmt.Errorf("paste only the bearer token, without the Bearer prefix, whitespace or control characters")
		}
	}
	return nil
}

func validateWebhookConfig(raw, mode, authMode string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("webhook URL must be an HTTPS URL without userinfo or fragment")
	}
	if mode != "notify" && mode != "forward" {
		return fmt.Errorf("mode must be notify or forward")
	}
	if authMode != "signature" && authMode != "bearer" {
		return fmt.Errorf("auth must be signature or bearer")
	}
	return netutil.ValidateBaseURL(raw)
}

func (s *Server) apiHermesEnroll(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	var in struct {
		InboxID string `json:"inbox_id"`
		Name    string `json:"name"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	gatewayID, secret, _, err := s.Service.CreateHermesRelay(r.Context(), p, in.InboxID, in.Name)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"gateway_id": gatewayID, "secret": secret, "connector_url": s.Service.Config.BaseURL, "env": hermesEnvBlock(s.Service.Config.BaseURL, gatewayID, secret)})
}
func (s *Server) apiHermesList(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	v, err := s.Service.Store.ListHermesConnections(r.Context(), p.AccountID)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	type item struct {
		ID, InboxID, Name, GatewayID, OutboundRole string
		LastAckEventID                             int64
		CreatedAt                                  time.Time
		LastConnectedAt                            *time.Time
	}
	out := []item{}
	for _, h := range v {
		out = append(out, item{h.ID, h.InboxID, h.Name, h.GatewayID, h.OutboundRole, h.LastAckEventID, h.CreatedAt, h.LastConnectedAt})
	}
	writeJSON(w, 200, out)
}

// apiHermesConnection updates a relay connection's outbound role. An Assistant
// role makes the relay draft-and-request-approval instead of sending.
func (s *Server) apiHermesConnection(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	var in struct {
		Role string `json:"role"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := s.Service.Store.SetHermesOutboundRole(r.Context(), p.AccountID, r.PathValue("id"), in.Role); err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "role": strings.ToLower(strings.TrimSpace(in.Role))})
}

func (s *Server) apiHermesDelete(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	if err := s.Service.Store.DeleteHermesConnection(r.Context(), p.AccountID, r.PathValue("id")); err != nil {
		mapStoreError(w, err)
		return
	}
	s.Service.Hub.CancelScope("hrm:" + r.PathValue("id"))
	w.WriteHeader(204)
}

// apiOpenClawEnroll creates an OpenClaw relay connector directly and returns
// its one-time credentials, mirroring the Hermes enroll endpoint. OpenClaw
// shares the relay transport; only the stored connector kind differs.
func (s *Server) apiOpenClawEnroll(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	var in struct {
		InboxID string `json:"inbox_id"`
		Name    string `json:"name"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	gatewayID, secret, _, err := s.Service.CreateRelay(r.Context(), p, in.InboxID, in.Name, store.KindOpenClaw)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"gateway_id": gatewayID, "secret": secret, "connector_url": s.Service.Config.BaseURL, "kind": "openclaw"})
}

// apiOpenClawList lists the account's OpenClaw relay connectors, never secrets.
func (s *Server) apiOpenClawList(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	v, err := s.Service.Store.ListRelayConnections(r.Context(), p.AccountID, store.KindOpenClaw)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	type item struct {
		ID, InboxID, Name, GatewayID, OutboundRole string
		LastAckEventID                             int64
		CreatedAt                                  time.Time
		LastConnectedAt                            *time.Time
	}
	out := []item{}
	for _, h := range v {
		out = append(out, item{h.ID, h.InboxID, h.Name, h.GatewayID, h.OutboundRole, h.LastAckEventID, h.CreatedAt, h.LastConnectedAt})
	}
	writeJSON(w, 200, out)
}

// apiOpenClawConnection updates an OpenClaw connector's outbound role.
func (s *Server) apiOpenClawConnection(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	var in struct {
		Role string `json:"role"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := s.Service.Store.SetHermesOutboundRole(r.Context(), p.AccountID, r.PathValue("id"), in.Role); err != nil {
		mapStoreError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "role": strings.ToLower(strings.TrimSpace(in.Role))})
}

// apiOpenClawDelete removes an OpenClaw connector and immediately closes its
// live relay socket.
func (s *Server) apiOpenClawDelete(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	if err := s.Service.Store.DeleteHermesConnection(r.Context(), p.AccountID, r.PathValue("id")); err != nil {
		mapStoreError(w, err)
		return
	}
	s.Service.Hub.CancelScope("hrm:" + r.PathValue("id"))
	w.WriteHeader(204)
}

// apiOpenClawSetupCode mints a one-time setup code for the OpenClaw plugin's
// setup wizard, plus the exact claim URL and a ready-to-paste CLI command.
// The code is returned once; only its hash is stored.
func (s *Server) apiOpenClawSetupCode(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !adminOnly(w, p) {
		return
	}
	var in struct {
		InboxID string `json:"inbox_id"`
		Name    string `json:"name"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	code, err := s.Service.CreateRelayEnrollCode(r.Context(), p, in.InboxID, in.Name, store.KindOpenClaw, 15*time.Minute)
	if err != nil {
		mapStoreError(w, err)
		return
	}
	base := strings.TrimRight(s.Service.Config.BaseURL, "/")
	writeJSON(w, 201, map[string]any{
		"code":       code,
		"expires_in": 900,
		"setup_url":  base + "/#" + code,
		"command":    "openclaw channels add --channel mammothmail --code " + base + "/#" + code,
	})
}

func (s *Server) mailgunIngest(w http.ResponseWriter, r *http.Request) {
	s.ingestProvider(w, r, "mailgun")
}

func (s *Server) ingestInbound(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("provider")
	// The legacy /internal/ingest/mailgun alias was removed. Mailgun must use
	// the raw-MIME endpoint, whose suffix is protocol-significant.
	if provider == "mailgun" {
		http.NotFound(w, r)
		return
	}
	// The MX provider does not accept webhook dispatch; its mail arrives through
	// the signed /internal/mx endpoints.
	if provider == "mx" || provider == "dialmx" {
		http.NotFound(w, r)
		return
	}
	s.ingestProvider(w, r, provider)
}

func (s *Server) ingestProvider(w http.ResponseWriter, r *http.Request, provider string) {
	// Bound the total request body before any transport reads it. The
	// transport itself applies a tighter per-message cap; this is a hard
	// ceiling that also covers multipart overhead and form fields.
	r.Body = http.MaxBytesReader(w, r.Body, s.Service.Config.MaxMessageBytes*3+1<<20)
	// Cap concurrent in-flight ingests per source address so an unauthenticated
	// caller cannot hold every shared slot while its signature is still
	// unverified and starve real deliveries.
	ipKey := rateLimitKey(clientIP(r, s.Service.Config))
	if !s.inboundPerIP.acquire(ipKey) {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many concurrent inbound requests", http.StatusTooManyRequests)
		return
	}
	defer s.inboundPerIP.release(ipKey)
	select {
	case s.inboundSem <- struct{}{}:
		defer func() { <-s.inboundSem }()
	case <-r.Context().Done():
		http.Error(w, "request cancelled", 499)
		return
	default:
		// Never queue unauthenticated callers behind the shared pool. A socket
		// read timeout does not bound time spent waiting without reading.
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many concurrent inbound requests", http.StatusTooManyRequests)
		return
	}
	ctx := r.Context()
	if provider == "resend" {
		// Resend posts metadata, then we fetch the MIME before persisting it.
		// A webhook caller can disconnect while that fetch is still running.
		// Keep the entire ingest (including the commit) alive independently,
		// bounded by the 30s metadata + 2m download limits plus commit time.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
	}
	m, dup, err := s.Service.IngestInbound(ctx, provider, r)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "recipient rejected", http.StatusNotAcceptable)
			return
		}
		if errors.Is(err, store.ErrQuota) {
			http.Error(w, "storage quota exceeded", http.StatusNotAcceptable)
			return
		}
		if errors.Is(err, transport.ErrUnknownProvider) {
			http.Error(w, "unknown inbound provider", http.StatusNotFound)
			return
		}
		if errors.Is(err, transport.ErrInboundUnauthorized) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if errors.Is(err, transport.ErrInboundIgnored) {
			// Acknowledge provider events that need no ingest so they are not
			// retried; nothing was persisted.
			writeJSON(w, 200, map[string]any{"accepted": true, "ignored": true})
			return
		}
		if errors.Is(err, app.ErrPartialIngest) {
			// A fan-out delivery stored at least one recipient but another
			// failed transiently. Answer a retryable failure (not 200) so the
			// provider resends: the stored recipients deduplicate and only the
			// missing inbox is delivered. This is never terminal — a provider
			// that treats it as permanent would silently drop the lost copy.
			s.Log.Warn("inbound partial fan-out", "provider", provider, "error", err)
			w.Header().Set("Retry-After", "60")
			http.Error(w, "partial delivery; retry", http.StatusInternalServerError)
			return
		}
		// Permanently invalid inbound messages (malformed MIME, oversize,
		// unsupported content type) are terminal: the provider should not
		// retry them.
		if isTerminalInboundError(err) {
			http.Error(w, "invalid message", http.StatusNotAcceptable)
			return
		}
		s.Log.Warn("inbound ingest failed", "provider", provider, "error", err)
		http.Error(w, "ingest failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, 200, map[string]any{"accepted": true, "duplicate": dup, "message_id": m.ID})
}

// isTerminalInboundError reports whether an inbound error is permanent and the
// provider should not retry the delivery.
func isTerminalInboundError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, prefix := range []string{
		"message too large",
		"body-mime missing",
		"invalid multipart boundary",
		"unsupported content type",
		"parse MIME:",
		"multipart without boundary",
		"too many multipart parts",
		"too many form fields",
		"too many envelope recipients",
		"invalid urlencoded form",
		"duplicate field",
		"multiple body-mime parts",
		"form field too large",
		"delivery id too long",
		"empty message",
		"too many mime parts",
		"mime nesting too deep",
		"too many header lines",
		"message header too large",
		"invalid envelope json",
		"multiple raw email parts",
		"raw email missing",
		"invalid raw email",
		"invalid webhook json",
	} {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}
