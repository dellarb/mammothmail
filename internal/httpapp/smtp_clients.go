package httpapp

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
)

const smtpPasswordLabel = "Copy these settings now. The password is shown only once."

func (s *Server) smtpLoginDetails(username, password string) string {
	cfg := s.Service.Config
	_, port, err := net.SplitHostPort(cfg.SMTPSubmissionAddr)
	if err != nil {
		return fmt.Sprintf("Username: %s\nPassword: %s", username, password)
	}
	host, encryption := cfg.SMTPSubmissionHost, "STARTTLS"
	if host == "" {
		if u, err := url.Parse(cfg.BaseURL); err == nil {
			host = u.Hostname()
		}
	}
	if cfg.SMTPSubmissionCertFile == "" {
		encryption = "None (plaintext, private networks only)"
	} else if !cfg.SMTPSubmissionRequireTLS {
		encryption = "STARTTLS (plaintext also accepted from private networks)"
	}
	return fmt.Sprintf("Host: %s\nPort: %s\nEncryption: %s\nUsername: %s\nPassword: %s", host, port, encryption, username, password)
}

func (s *Server) uiUpdateSMTPClient(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !p.Admin {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	if err := s.Service.Store.UpdateSMTPClientRole(r.Context(), p.AccountID, r.PathValue("id"), r.Form.Get("role")); err != nil {
		s.uiError(w, err, http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/?notice=SMTP+client+updated", http.StatusSeeOther)
}

func (s *Server) uiRotateSMTPClient(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !p.Admin {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	password, err := s.Service.Store.RotateSMTPClient(r.Context(), p.AccountID, id)
	if err != nil {
		s.uiError(w, err, 400)
		return
	}
	details := s.smtpLoginDetails(id, password)
	if wantsJSON(r) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{"notice": "SMTP password rotated", "label": smtpPasswordLabel, "secret": details})
		return
	}
	s.flashSecret(w, r, "SMTP password rotated", smtpPasswordLabel, details)
}

func (s *Server) uiDeleteSMTPClient(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !p.Admin {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	if err := s.Service.Store.RevokeSMTPClient(r.Context(), p.AccountID, r.PathValue("id")); err != nil {
		s.uiError(w, err, 400)
		return
	}
	http.Redirect(w, r, "/?notice=SMTP+client+revoked", http.StatusSeeOther)
}
