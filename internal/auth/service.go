package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type StaticConfig struct {
	IssuerURL    string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	SessionTTL   time.Duration
	CookieSecret []byte
	HTTPClient   *http.Client
}

// Service handles OIDC login and session cookies.
type Service struct {
	provider   *oidc.Provider
	verifier   *oidc.IDTokenVerifier
	oauth2     oauth2.Config
	secret     []byte
	ttl        time.Duration
	httpClient *http.Client
	mu         sync.Mutex
	sessions   map[string]sessionPayload
}

// EnableServerSessions is called before serving requests in authorization mode.
func (s *Service) EnableServerSessions() { s.sessions = make(map[string]sessionPayload) }

func (s *Service) Identity(id string) (string, []string, bool) {
	p, ok := s.lookup(id)
	return p.Sub, p.Groups, ok
}

// OIDCIdentity returns only claims from the verified server-side login.
func (s *Service) OIDCIdentity(id string) (string, string, []string, bool) {
	p, ok := s.lookup(id)
	return p.Issuer, p.Sub, p.Groups, ok && p.Issuer != "" && p.Sub != ""
}

func (s *Service) lookup(id string) (sessionPayload, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.sessions[id]
	if ok && !time.Now().Before(p.Exp) {
		delete(s.sessions, id)
		return sessionPayload{}, false
	}
	return p, ok
}

func NewService(ctx context.Context, cfg StaticConfig) (*Service, error) {
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 24 * time.Hour
	}
	if len(cfg.CookieSecret) == 0 {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		cfg.CookieSecret = b
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	ctx = oidc.ClientContext(ctx, client)
	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, err
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	return &Service{
		provider:   provider,
		verifier:   verifier,
		httpClient: client,
		oauth2: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  cfg.RedirectURL,
			Endpoint:     provider.Endpoint(),
			Scopes:       []string{oidc.ScopeOpenID, "profile", "email"},
		},
		secret: cfg.CookieSecret,
		ttl:    cfg.SessionTTL,
	}, nil
}

func (s *Service) Wrap(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth2/login", s.handleLogin)
	mux.HandleFunc("GET /oauth2/callback", s.handleCallback)
	mux.HandleFunc("GET /oauth2/logout", s.handleLogout)
	mux.Handle("/", s.middleware(next))
	return mux
}

func (s *Service) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.sessions != nil && isAPIPath(r.URL.Path) {
			w.Header().Set("Cache-Control", "no-store")
		}
		if isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		sess, err := s.sessionFromRequest(r)
		if err != nil {
			if isAPIPath(r.URL.Path) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			rd := r.URL.Path
			if r.URL.RawQuery != "" {
				rd += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, "/oauth2/login?rd="+url.QueryEscape(rd), http.StatusFound)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess)))
	})
}

const pkceCookie = "alertwall_pkce"

type pkcePayload struct {
	State    string `json:"state"`
	Verifier string `json:"verifier"`
	RD       string `json:"rd"`
}

func (s *Service) handleLogin(w http.ResponseWriter, r *http.Request) {
	rd := r.URL.Query().Get("rd")
	if rd == "" {
		rd = "/wall"
	}
	// A second login while the IdP redirect is in flight must not rotate state:
	// the callback still carries the first state, and a new cookie is a mismatch.
	if pkce, ok := pkceFromRequest(r); ok {
		pkce.RD = rd
		setPKCECookie(w, r, pkce)
		s.redirectToProvider(w, r, pkce)
		return
	}
	verifier := oauth2.GenerateVerifier()
	state, _ := randToken()
	pkce := pkcePayload{State: state, Verifier: verifier, RD: rd}
	setPKCECookie(w, r, pkce)
	s.redirectToProvider(w, r, pkce)
}

func (s *Service) redirectToProvider(w http.ResponseWriter, r *http.Request, pkce pkcePayload) {
	authURL := s.oauth2.AuthCodeURL(pkce.State, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(pkce.Verifier))
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Service) handleCallback(w http.ResponseWriter, r *http.Request) {
	pkce, ok := pkceFromRequest(r)
	if !ok {
		http.Error(w, "missing pkce cookie", http.StatusBadRequest)
		return
	}
	if r.URL.Query().Get("state") != pkce.State {
		clearPKCECookie(w, r)
		http.Redirect(w, r, "/oauth2/login", http.StatusFound)
		return
	}
	exCtx := r.Context()
	if s.httpClient != nil {
		exCtx = context.WithValue(exCtx, oauth2.HTTPClient, s.httpClient)
	}
	tok, err := s.oauth2.Exchange(exCtx, r.URL.Query().Get("code"), oauth2.VerifierOption(pkce.Verifier))
	if err != nil {
		http.Error(w, "token exchange failed", http.StatusUnauthorized)
		return
	}
	rawID, ok := tok.Extra("id_token").(string)
	if !ok || rawID == "" {
		http.Error(w, "missing id_token", http.StatusUnauthorized)
		return
	}
	idTok, err := s.verifier.Verify(r.Context(), rawID)
	if err != nil {
		http.Error(w, "invalid id_token", http.StatusUnauthorized)
		return
	}
	var claims struct {
		Email  string   `json:"email"`
		Groups []string `json:"claims"`
	}
	if err := idTok.Claims(&claims); err != nil && s.sessions != nil {
		http.Error(w, "invalid identity claims", http.StatusUnauthorized)
		return
	}
	payload := sessionPayload{
		Issuer: idTok.Issuer,
		Sub:    idTok.Subject,
		Email:  claims.Email,
		Exp:    time.Now().Add(s.ttl),
	}
	var sess string
	if s.sessions == nil {
		sess, err = signSession(s.secret, payload)
	} else {
		if payload.Sub == "" {
			http.Error(w, "missing subject", http.StatusUnauthorized)
			return
		}
		payload.Exp = minTime(payload.Exp, idTok.Expiry)
		payload.Groups = claims.Groups
		sess, err = randToken()
		if err == nil {
			payload.ID = sess
			s.mu.Lock()
			for id, prior := range s.sessions {
				if !time.Now().Before(prior.Exp) {
					delete(s.sessions, id)
				}
			}
			if prior, e := r.Cookie(sessionCookieName); e == nil {
				delete(s.sessions, prior.Value)
			}
			s.sessions[sess] = payload
			s.mu.Unlock()
		}
	}
	if err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sess,
		Path:     "/",
		MaxAge:   max(1, int(time.Until(payload.Exp).Seconds())),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || isHTTPS(r),
	})
	rd := pkce.RD
	if rd == "" {
		rd = "/wall"
	}
	clearPKCECookie(w, r)
	http.Redirect(w, r, rd, http.StatusFound)
}

func pkceFromRequest(r *http.Request) (pkcePayload, bool) {
	c, err := r.Cookie(pkceCookie)
	if err != nil || c.Value == "" {
		return pkcePayload{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return pkcePayload{}, false
	}
	var pkce pkcePayload
	if err := json.Unmarshal(raw, &pkce); err != nil || pkce.State == "" || pkce.Verifier == "" {
		return pkcePayload{}, false
	}
	return pkce, true
}

func setPKCECookie(w http.ResponseWriter, r *http.Request, pkce pkcePayload) {
	payload, _ := json.Marshal(pkce)
	http.SetCookie(w, &http.Cookie{
		Name:     pkceCookie,
		Value:    base64.RawURLEncoding.EncodeToString(payload),
		Path:     "/",
		MaxAge:   600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || isHTTPS(r),
	})
}

func clearPKCECookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     pkceCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || isHTTPS(r),
	})
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) {
	if s.sessions != nil {
		if c, err := r.Cookie(sessionCookieName); err == nil {
			s.mu.Lock()
			delete(s.sessions, c.Value)
			s.mu.Unlock()
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/wall", http.StatusFound)
}

func (s *Service) sessionFromRequest(r *http.Request) (sessionPayload, error) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return sessionPayload{}, err
	}
	if s.sessions != nil {
		if p, ok := s.lookup(c.Value); ok {
			return p, nil
		}
		return sessionPayload{}, http.ErrNoCookie
	}
	return parseSession(s.secret, c.Value)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func randToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func isHTTPS(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-Proto") == "https" {
		return true
	}
	return r.TLS != nil
}
