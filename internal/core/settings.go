package core

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// EngineSettingKeys are the engine settings the UI may change, in the order
// the settings page shows them. The engine has the same list (SETTING_KEYS
// in entrypoint.sh) and validates every value again when it reads them.
var EngineSettingKeys = []string{
	"MASTER_CONTAINER",
	"MASTER_HEALTH_TIMEOUT",
	"RESTART_WAIT_TIME",
	"RESTART_STOPPED_DEPENDENTS",
	"FIX_STALE_ON_START",
	"SKIP_COMPOSE_DEPENDENTS",
	"RECREATE_COMPOSE_DEPENDENTS",
	"MAX_LOG_LINES",
}

// SettingsFile and ReloadFlag are shared with the engine.
const (
	SettingsFile = "/config/settings.conf"
	ReloadFlag   = "/tmp/cnaf/reload"
)

var containerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// IsEngineSetting reports whether key is one of EngineSettingKeys.
func IsEngineSetting(key string) bool {
	for _, k := range EngineSettingKeys {
		if k == key {
			return true
		}
	}
	return false
}

// NormalizeEngineSetting checks a value for a setting and returns it in the
// form the engine reads. The rules match setting_valid in entrypoint.sh. The
// error text is shown to the user.
func NormalizeEngineSetting(key, value string) (string, error) {
	value = strings.TrimSpace(value)
	switch key {
	case "MASTER_CONTAINER":
		var names []string
		seen := map[string]bool{}
		for _, p := range strings.Split(value, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if !containerName.MatchString(p) || len(p) > 128 {
				return "", fmt.Errorf("%q is not a valid container name", p)
			}
			if !seen[p] {
				seen[p] = true
				names = append(names, p)
			}
		}
		if len(names) == 0 {
			return "", errors.New("name at least one master container")
		}
		return strings.Join(names, ","), nil
	case "MASTER_HEALTH_TIMEOUT", "RESTART_WAIT_TIME", "MAX_LOG_LINES":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 || n > 999999 {
			return "", errors.New("must be a whole number from 0 to 999999")
		}
		if key == "MAX_LOG_LINES" && n < 100 {
			return "", errors.New("must be at least 100")
		}
		return strconv.Itoa(n), nil
	case "RESTART_STOPPED_DEPENDENTS", "FIX_STALE_ON_START", "SKIP_COMPOSE_DEPENDENTS", "RECREATE_COMPOSE_DEPENDENTS":
		if value != "true" && value != "false" {
			return "", errors.New("must be true or false")
		}
		return value, nil
	}
	return "", errors.New("not a setting")
}

// EnvLocked reports whether the container sets this setting itself, as the
// engine recorded it in state.json. The UI cannot look at its own
// environment for this: the engine fills the variables in with defaults
// before starting the UI, and they stay exported, so every setting would
// look set. A nil state (the engine is still starting) counts as locked.
func EnvLocked(st *EngineState, key string) bool {
	if st == nil {
		return true
	}
	return st.Settings[key].Source == "env"
}

// ReadSettingsFile reads settings.conf. Unknown keys and invalid values are
// dropped, as the engine does. A missing file is an empty set.
func ReadSettingsFile(path string) (map[string]string, error) {
	out := map[string]string{}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSuffix(sc.Text(), "\r"), "=")
		if !ok || !IsEngineSetting(k) {
			continue
		}
		if nv, err := NormalizeEngineSetting(k, v); err == nil {
			out[k] = nv
		}
	}
	return out, sc.Err()
}

// FormatSettingsFile renders settings as settings.conf. Values have been
// through NormalizeEngineSetting, which leaves no newline or control byte,
// so a value can never start a second line.
func FormatSettingsFile(values map[string]string) []byte {
	var b bytes.Buffer
	b.WriteString("# Written by the CNAF web UI. A container variable with a value wins over\n")
	b.WriteString("# the same setting here.\n")
	for _, k := range EngineSettingKeys {
		if v, ok := values[k]; ok {
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		}
	}
	return b.Bytes()
}
