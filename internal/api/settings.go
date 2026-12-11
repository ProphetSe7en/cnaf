package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"cnaf/internal/auth"
	"cnaf/internal/core"
	"cnaf/internal/netsec"
	"cnaf/internal/utils"
)

// settingsMu serialises saves, so two tabs saving at once cannot interleave
// a read-modify-write of the same file.
var settingsMu sync.Mutex

type engineSettingView struct {
	Key    string `json:"key"`
	Value  string `json:"value"`  // the value the engine runs with
	Source string `json:"source"` // env, ui or default
	Locked bool   `json:"locked"` // set by a container variable, read-only here
}

type securityView struct {
	Authentication         string `json:"authentication"`
	AuthenticationRequired string `json:"authenticationRequired"`
	TrustedNetworks        string `json:"trustedNetworks"`
	TrustedProxies         string `json:"trustedProxies"`
	SessionTTLDays         int    `json:"sessionTtlDays"`
	TrustedNetworksLocked  bool   `json:"trustedNetworksLocked"`
	TrustedProxiesLocked   bool   `json:"trustedProxiesLocked"`
}

// handleGetSettings is GET /api/settings.
func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	st, err := core.ReadEngineState(s.Paths.State)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("settings: read engine state: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the engine state")
		return
	}
	engine := make([]engineSettingView, 0, len(core.EngineSettingKeys))
	for _, k := range core.EngineSettingKeys {
		v := engineSettingView{Key: k, Locked: core.EnvLocked(st, k)}
		if st != nil {
			if cur, ok := st.Settings[k]; ok {
				v.Value, v.Source = cur.Value, cur.Source
			}
		}
		engine = append(engine, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"engine":   engine,
		"security": s.securitySnapshot(),
	})
}

func (s *Server) securitySnapshot() securityView {
	cfg := s.Auth.Config()
	uc, _ := core.ReadUIConfig(s.UIConfigPath)
	v := securityView{
		Authentication:         string(cfg.Mode),
		AuthenticationRequired: string(cfg.Requirement),
		SessionTTLDays:         int(cfg.SessionTTL / (24 * time.Hour)),
		TrustedNetworks:        uc.TrustedNetworks,
		TrustedProxies:         uc.TrustedProxies,
		TrustedNetworksLocked:  cfg.TrustedNetworksLocked,
		TrustedProxiesLocked:   cfg.TrustedProxiesLocked,
	}
	if cfg.TrustedNetworksLocked {
		v.TrustedNetworks = cfg.TrustedNetworksRaw
	}
	if cfg.TrustedProxiesLocked {
		v.TrustedProxies = cfg.TrustedProxiesRaw
	}
	return v
}

func decodeBody(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// handlePutEngineSettings is PUT /api/settings/engine. The body maps setting
// names to values; an empty value removes the UI's value so the default
// applies. Settings not in the body keep their saved value. A setting that a
// container variable sets cannot be changed here.
func (s *Server) handlePutEngineSettings(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	settingsMu.Lock()
	defer settingsMu.Unlock()

	current, err := core.ReadSettingsFile(s.SettingsPath)
	if err != nil {
		log.Printf("settings: read %s: %v", s.SettingsPath, err)
		writeError(w, http.StatusInternalServerError, "could not read the saved settings")
		return
	}
	st, err := core.ReadEngineState(s.Paths.State)
	if err != nil {
		// Without the engine's state there is no telling which settings
		// the container sets itself.
		writeError(w, http.StatusServiceUnavailable, "CNAF is still starting; try again in a moment")
		return
	}
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	changed := false
	for _, k := range keys {
		v := body[k]
		if !core.IsEngineSetting(k) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("%s cannot be changed here", k))
			return
		}
		if core.EnvLocked(st, k) {
			// T77: sending back the value it already has is not a change.
			if nv, err := core.NormalizeEngineSetting(k, v); err == nil && nv == st.Settings[k].Value {
				continue
			}
			writeError(w, http.StatusForbidden, fmt.Sprintf("%s is set in the container. Change it in the Unraid template or compose file.", k))
			return
		}
		if v == "" {
			if _, ok := current[k]; ok {
				delete(current, k)
				changed = true
			}
			continue
		}
		nv, err := core.NormalizeEngineSetting(k, v)
		if err != nil {
			// User-facing validation message, no internals (T76 exception).
			writeError(w, http.StatusBadRequest, fmt.Sprintf("%s: %v", k, err))
			return
		}
		if current[k] != nv {
			current[k] = nv
			changed = true
		}
	}
	if !changed {
		writeJSON(w, http.StatusOK, map[string]any{"saved": false, "reload": false})
		return
	}
	if err := utils.AtomicWriteFile(s.SettingsPath, core.FormatSettingsFile(current), 0o644); err != nil {
		log.Printf("settings: write %s: %v", s.SettingsPath, err)
		writeError(w, http.StatusInternalServerError, "could not save the settings")
		return
	}
	_ = os.Chown(s.SettingsPath, 99, 100)
	if err := touch(s.ReloadFlag); err != nil {
		log.Printf("settings: reload flag: %v", err)
		writeError(w, http.StatusInternalServerError, "saved, but could not tell CNAF to reload")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": true, "reload": true})
}

func touch(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

// securityBody is PUT /api/settings/security. Same rules as constat's
// Security panel.
type securityBody struct {
	Authentication         string `json:"authentication"`
	AuthenticationRequired string `json:"authenticationRequired"`
	TrustedNetworks        string `json:"trustedNetworks"`
	TrustedProxies         string `json:"trustedProxies"`
	SessionTTLDays         int    `json:"sessionTtlDays"`
	ConfirmPassword        string `json:"confirmPassword"`
}

func (s *Server) handlePutSecuritySettings(w http.ResponseWriter, r *http.Request) {
	var b securityBody
	if err := decodeBody(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	settingsMu.Lock()
	defer settingsMu.Unlock()

	switch b.Authentication {
	case "forms", "basic", "none":
	default:
		writeError(w, http.StatusBadRequest, "authentication must be forms, basic or none")
		return
	}
	switch b.AuthenticationRequired {
	case "enabled", "disabled_for_local_addresses":
	default:
		writeError(w, http.StatusBadRequest, "authenticationRequired must be enabled or disabled_for_local_addresses")
		return
	}
	if b.SessionTTLDays < 1 || b.SessionTTLDays > 365 {
		writeError(w, http.StatusBadRequest, "sessionTtlDays must be from 1 to 365")
		return
	}

	existing, err := core.ReadUIConfig(s.UIConfigPath)
	if err != nil {
		log.Printf("security: read %s: %v", s.UIConfigPath, err)
		writeError(w, http.StatusInternalServerError, "could not read the saved security settings")
		return
	}
	cfg := s.Auth.Config()
	// T77: a locked field may be sent back unchanged (as the effective value
	// or as what is on disk); anything else is a change and refused.
	if cfg.TrustedNetworksLocked &&
		!sameNetworks(b.TrustedNetworks, cfg.TrustedNetworksRaw) && !sameNetworks(b.TrustedNetworks, existing.TrustedNetworks) {
		writeError(w, http.StatusForbidden, "Trusted Networks is set in the container (TRUSTED_NETWORKS). Change it in the Unraid template or compose file.")
		return
	}
	if cfg.TrustedProxiesLocked &&
		!sameProxies(b.TrustedProxies, cfg.TrustedProxiesRaw) && !sameProxies(b.TrustedProxies, existing.TrustedProxies) {
		writeError(w, http.StatusForbidden, "Trusted Proxies is set in the container (TRUSTED_PROXIES). Change it in the Unraid template or compose file.")
		return
	}

	newCfg := cfg
	newCfg.Mode = auth.AuthMode(b.Authentication)
	newCfg.Requirement = auth.Requirement(b.AuthenticationRequired)
	newCfg.SessionTTL = time.Duration(b.SessionTTLDays) * 24 * time.Hour
	if !cfg.TrustedNetworksLocked {
		nets, err := netsec.ParseTrustedNetworks(b.TrustedNetworks)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("Trusted Networks: %v", err))
			return
		}
		newCfg.TrustedNetworks = nets
	}
	if !cfg.TrustedProxiesLocked {
		ips, err := netsec.ParseTrustedProxies(b.TrustedProxies)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("Trusted Proxies: %v", err))
			return
		}
		newCfg.TrustedProxies = ips
	}
	if err := auth.ValidateConfig(newCfg); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Security settings: %v", err))
		return
	}
	// Any change to who gets in needs the password, not only turning login
	// off: someone the local exception lets in could otherwise widen Trusted
	// Networks or clear Trusted Proxies and open the door just as well. Only
	// the session length can be changed without it. Saving while login is
	// off always asks.
	cur := s.securitySnapshot()
	trustChanged := b.Authentication == "none" ||
		b.Authentication != cur.Authentication ||
		b.AuthenticationRequired != cur.AuthenticationRequired ||
		(!cfg.TrustedNetworksLocked && !sameNetworks(b.TrustedNetworks, cur.TrustedNetworks)) ||
		(!cfg.TrustedProxiesLocked && !sameProxies(b.TrustedProxies, cur.TrustedProxies))
	// The answers carry "password" so the page can tell them from an
	// expired session, which is a plain 401 from the auth middleware.
	if trustChanged {
		if b.ConfirmPassword == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Enter your current password to change who can sign in.", "password": "required"})
			return
		}
		if !s.Auth.VerifyPassword(s.Auth.Username(), b.ConfirmPassword) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "That is not the current password.", "password": "wrong"})
			return
		}
	}

	// Apply first, then write: a setting the store refuses never reaches
	// the file that the next start reads.
	if err := s.Auth.UpdateConfig(newCfg); err != nil {
		log.Printf("security: apply: %v", err)
		writeError(w, http.StatusInternalServerError, "could not apply the security settings; nothing was saved")
		return
	}
	next := core.UIConfig{
		Authentication:         b.Authentication,
		AuthenticationRequired: b.AuthenticationRequired,
		SessionTTLDays:         b.SessionTTLDays,
		TrustedNetworks:        b.TrustedNetworks,
		TrustedProxies:         b.TrustedProxies,
	}
	// A locked value stays out of the file, or removing the container
	// variable later would leave it behind as if someone had chosen it.
	if cfg.TrustedNetworksLocked {
		next.TrustedNetworks = existing.TrustedNetworks
	}
	if cfg.TrustedProxiesLocked {
		next.TrustedProxies = existing.TrustedProxies
	}
	data, _ := json.MarshalIndent(next, "", "  ")
	if err := utils.AtomicWriteFile(s.UIConfigPath, append(data, '\n'), 0o644); err != nil {
		log.Printf("security: write %s: %v", s.UIConfigPath, err)
		writeError(w, http.StatusInternalServerError, "applied, but could not save; it is lost when CNAF restarts")
		return
	}
	_ = os.Chown(s.UIConfigPath, 99, 100)
	writeJSON(w, http.StatusOK, map[string]any{"saved": true, "security": s.securitySnapshot()})
}

func sameNetworks(a, b string) bool {
	as, errA := netsec.ParseTrustedNetworks(a)
	bs, errB := netsec.ParseTrustedNetworks(b)
	if errA != nil || errB != nil {
		return false
	}
	return sameStrings(len(as), func(i int) string { return as[i].String() }, len(bs), func(i int) string { return bs[i].String() })
}

func sameProxies(a, b string) bool {
	as, errA := netsec.ParseTrustedProxies(a)
	bs, errB := netsec.ParseTrustedProxies(b)
	if errA != nil || errB != nil {
		return false
	}
	return sameStrings(len(as), func(i int) string { return as[i].String() }, len(bs), func(i int) string { return bs[i].String() })
}

func sameStrings(na int, a func(int) string, nb int, b func(int) string) bool {
	if na != nb {
		return false
	}
	x, y := make([]string, na), make([]string, nb)
	for i := range x {
		x[i] = a(i)
	}
	for i := range y {
		y[i] = b(i)
	}
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// handleActivity is GET /api/activity: the last passes, grouped.
func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	ev, err := core.ReadEvents(s.Paths.Events, 2000)
	if err != nil {
		log.Printf("activity: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the activity")
		return
	}
	limit := intParam(r, "limit", 20, 100)
	writeJSON(w, http.StatusOK, map[string]any{"passes": core.GroupPasses(ev, limit)})
}
