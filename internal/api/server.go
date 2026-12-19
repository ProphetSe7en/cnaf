// Package api serves the CNAF web UI and its JSON API.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"cnaf/internal/auth"
	"cnaf/internal/core"
	"cnaf/internal/docker"
	"cnaf/internal/netsec"
	"cnaf/internal/utils"
)

// Version is set at build time.
var Version = "dev"

// Server holds what the handlers need.
type Server struct {
	Docker       *docker.Client
	Paths        core.Paths
	Auth         *auth.Store
	Hub          *Hub
	SettingsPath string // settings.conf, shared with the engine
	ReloadFlag   string // touched to make the engine reload
	UIConfigPath string // ui.json, the UI's own security settings
}

// Handler builds the full handler chain: routes, then auth, CSRF and
// security headers. static is the embedded UI.
func (s *Server) Handler(ctx context.Context, static fs.FS) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("GET /api/log", s.handleLog)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("GET /api/activity", s.handleActivity)
	mux.Handle("GET /api/stream", s.Hub)
	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings/engine", s.handlePutEngineSettings)
	// Rate limited: the body can carry the password.
	mux.Handle("PUT /api/settings/security", auth.AuthRateLimitMiddleware(s.Auth)(http.HandlerFunc(s.handlePutSecuritySettings)))

	ah := &AuthHandlers{Store: s.Auth}
	rl := auth.AuthRateLimitMiddleware(s.Auth)
	mux.HandleFunc("GET /setup", ah.handleSetupPage)
	mux.Handle("POST /setup", rl(http.HandlerFunc(ah.handleSetupSubmit)))
	mux.HandleFunc("GET /login", ah.handleLoginPage)
	mux.Handle("POST /login", rl(http.HandlerFunc(ah.handleLoginSubmit)))
	mux.HandleFunc("POST /logout", ah.handleLogout)
	mux.HandleFunc("GET /api/auth/status", ah.handleAuthStatus)
	mux.HandleFunc("GET /api/auth/api-key", ah.handleGetAPIKey)
	mux.HandleFunc("POST /api/auth/regenerate-api-key", ah.handleRegenAPIKey)
	mux.Handle("POST /api/auth/change-password", rl(http.HandlerFunc(ah.handleChangePassword)))

	mux.Handle("/", http.FileServer(http.FS(static)))

	utils.SafeGo("session-cleanup", func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Auth.CleanupExpiredSessions()
			}
		}
	})

	var h http.Handler = s.Auth.Middleware(mux)
	h = s.Auth.CSRFMiddleware(h)
	h = auth.SecurityHeadersMiddleware(h)
	h = contentSecurityPolicy(h)
	return h
}

// contentSecurityPolicy is CNAF-local, on top of the mirrored security
// headers. The UI loads nothing from other origins. Inline styles are allowed
// for the server-rendered login and setup pages; scripts are never inline.
func contentSecurityPolicy(next http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleState returns the engine's settings and, per master, its dependents.
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	st, err := core.ReadEngineState(s.Paths.State)
	if errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusOK, map[string]any{"version": Version, "engine": nil, "masters": []any{}, "cutOff": []any{}})
		return
	}
	if err != nil {
		log.Printf("state: read engine state: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the engine state")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	masters, cutOff, err := core.Topology(ctx, s.Docker, st.Masters, s.Paths.Templates)
	if err != nil {
		log.Printf("state: topology: %v", err)
		writeError(w, http.StatusBadGateway, "could not read containers from Docker")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version": Version,
		"engine":  st,
		"masters": masters,
		"cutOff":  cutOff,
	})
}

func intParam(r *http.Request, name string, def, max int) int {
	v, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get(name)))
	if err != nil || v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

func (s *Server) handleLog(w http.ResponseWriter, r *http.Request) {
	lines, err := core.TailLines(s.Paths.Log, intParam(r, "lines", 500, 5000))
	if err != nil {
		log.Printf("log: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the log")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lines": lines})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	ev, err := core.ReadEvents(s.Paths.Events, intParam(r, "limit", 500, 2000))
	if err != nil {
		log.Printf("events: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the activity")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": ev})
}

// InitAuth builds the auth store from ui.json and the environment, the same
// way constat does: TRUSTED_NETWORKS and TRUSTED_PROXIES set in the
// container lock those fields. Refuses to start on a bad configuration.
func InitAuth(uiConfigPath string) *auth.Store {
	cfg := auth.DefaultConfig()
	uc, err := core.ReadUIConfig(uiConfigPath)
	if err != nil {
		log.Fatalf("auth: %s does not parse: %v", uiConfigPath, err)
	}
	if uc.Authentication != "" {
		cfg.Mode = auth.AuthMode(uc.Authentication)
	}
	if uc.AuthenticationRequired != "" {
		cfg.Requirement = auth.Requirement(uc.AuthenticationRequired)
	}
	if uc.SessionTTLDays > 0 {
		cfg.SessionTTL = time.Duration(uc.SessionTTLDays) * 24 * time.Hour
	}
	if uc.TrustedProxies != "" {
		ips, err := netsec.ParseTrustedProxies(uc.TrustedProxies)
		if err != nil {
			log.Fatalf("auth: invalid trusted proxies in %s: %v", uiConfigPath, err)
		}
		cfg.TrustedProxies = ips
	}
	if uc.TrustedNetworks != "" {
		nets, err := netsec.ParseTrustedNetworks(uc.TrustedNetworks)
		if err != nil {
			log.Fatalf("auth: invalid trusted networks in %s: %v", uiConfigPath, err)
		}
		cfg.TrustedNetworks = nets
	}
	if env := strings.TrimSpace(os.Getenv("TRUSTED_NETWORKS")); env != "" {
		nets, err := netsec.ParseTrustedNetworks(env)
		if err != nil {
			log.Fatalf("auth: invalid TRUSTED_NETWORKS: %v", err)
		}
		cfg.TrustedNetworks = nets
		cfg.TrustedNetworksLocked = true
		cfg.TrustedNetworksRaw = env
		log.Printf("auth: trusted networks set by TRUSTED_NETWORKS (%d entries)", len(nets))
	}
	if env := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES")); env != "" {
		ips, err := netsec.ParseTrustedProxies(env)
		if err != nil {
			log.Fatalf("auth: invalid TRUSTED_PROXIES: %v", err)
		}
		cfg.TrustedProxies = ips
		cfg.TrustedProxiesLocked = true
		cfg.TrustedProxiesRaw = env
		log.Printf("auth: trusted proxies set by TRUSTED_PROXIES (%d entries)", len(ips))
	}
	if err := auth.ValidateConfig(cfg); err != nil {
		log.Fatalf("auth: refusing to start: %v", err)
	}
	store := auth.NewStore(cfg)
	if _, err := store.Load(); err != nil {
		log.Fatalf("auth: load credentials: %v", err)
	}
	if store.IsConfigured() {
		log.Printf("auth: mode=%s required=%s", cfg.Mode, cfg.Requirement)
	} else {
		log.Printf("auth: no account yet, the first visit goes to /setup")
	}
	// Behind a reverse proxy on the Docker network, every request comes from
	// the proxy's private address. Without TRUSTED_PROXIES that counts as
	// local, so the LAN exception would let the internet in.
	if cfg.Mode != auth.ModeNone && cfg.Requirement == auth.RequireExtLocal && len(cfg.TrustedProxies) == 0 {
		log.Printf("auth: local addresses skip login. If CNAF is behind a reverse proxy (SWAG, NPM, Traefik), set Trusted Proxies, or every request through it counts as local.")
	}
	if cfg.Mode == auth.ModeNone {
		log.Printf("auth: WARNING, authentication is disabled. Anyone who can reach this port controls what CNAF watches.")
	}
	return store
}
