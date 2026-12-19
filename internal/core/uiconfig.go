package core

import (
	"encoding/json"
	"errors"
	"os"
)

// UIConfigPath holds the web UI's own settings: how people log in. The
// engine's settings live in settings.conf; credentials in auth.json.
const UIConfigPath = "/config/ui.json"

// UIConfig is the web UI's own, non-secret settings. Empty fields mean the
// default (the same defaults as constat).
type UIConfig struct {
	Authentication         string `json:"authentication,omitempty"`         // forms, basic, none
	AuthenticationRequired string `json:"authenticationRequired,omitempty"` // enabled, disabled_for_local_addresses
	TrustedNetworks        string `json:"trustedNetworks,omitempty"`
	TrustedProxies         string `json:"trustedProxies,omitempty"`
	SessionTTLDays         int    `json:"sessionTtlDays,omitempty"`
}

// ReadUIConfig reads ui.json. A missing file gives the defaults. A file that
// does not parse is an error: auth settings must never silently fall back.
func ReadUIConfig(path string) (UIConfig, error) {
	var c UIConfig
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(b, &c)
	return c, err
}
