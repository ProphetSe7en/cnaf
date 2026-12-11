package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeEngineSetting(t *testing.T) {
	good := map[[2]string]string{
		{"MASTER_CONTAINER", " vpn-gateway , GluetunVPN,vpn-gateway "}: "vpn-gateway,GluetunVPN",
		{"MASTER_HEALTH_TIMEOUT", "300"}:                                "300",
		{"MASTER_HEALTH_TIMEOUT", "0"}:                                  "0",
		{"MAX_LOG_LINES", "1000"}:                                       "1000",
		{"FIX_STALE_ON_START", "false"}:                                 "false",
	}
	for in, want := range good {
		got, err := NormalizeEngineSetting(in[0], in[1])
		if err != nil || got != want {
			t.Errorf("%v: got %q, %v; want %q", in, got, err, want)
		}
	}
	bad := [][2]string{
		{"MASTER_CONTAINER", ""},
		{"MASTER_CONTAINER", ","},
		{"MASTER_CONTAINER", "a,--help"},
		{"MASTER_CONTAINER", "Glue tun"},
		{"MASTER_CONTAINER", "a\nRESTART_WAIT_TIME=1"},
		{"MASTER_CONTAINER", "a;touch /tmp/x"},
		{"MASTER_CONTAINER", "$(id)"},
		{"RESTART_WAIT_TIME", "-1"},
		{"RESTART_WAIT_TIME", "1e3"},
		{"RESTART_WAIT_TIME", "1000000"},
		{"MAX_LOG_LINES", "10"},
		{"FIX_STALE_ON_START", "yes"},
		{"WEB_UI", "true"},
	}
	for _, in := range bad {
		if got, err := NormalizeEngineSetting(in[0], in[1]); err == nil {
			t.Errorf("%v accepted as %q", in, got)
		}
	}
}

func TestSettingsFileRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.conf")
	os.WriteFile(p, []byte("# comment\nRESTART_WAIT_TIME=20\nEVIL=1\nMAX_LOG_LINES=abc\nMASTER_CONTAINER=a,b\r\n"), 0o644)
	got, err := ReadSettingsFile(p)
	if err != nil || len(got) != 2 || got["RESTART_WAIT_TIME"] != "20" || got["MASTER_CONTAINER"] != "a,b" {
		t.Fatalf("got %v, %v", got, err)
	}
	out := string(FormatSettingsFile(got))
	if !strings.Contains(out, "MASTER_CONTAINER=a,b\nRESTART_WAIT_TIME=20\n") {
		t.Fatalf("format: %q", out)
	}
}

func TestEnvLockedFromEngineState(t *testing.T) {
	st := &EngineState{Settings: map[string]Setting{
		"RESTART_WAIT_TIME": {Value: "15", Source: "env"},
		"MAX_LOG_LINES":     {Value: "1000", Source: "default"},
	}}
	if !EnvLocked(st, "RESTART_WAIT_TIME") || EnvLocked(st, "MAX_LOG_LINES") {
		t.Error("lock must follow the engine's recorded source")
	}
	if !EnvLocked(nil, "MAX_LOG_LINES") {
		t.Error("unknown state must count as locked")
	}
}

func ev(ts, pass, master, step, state, target string, detail map[string]string) Event {
	return Event{TS: ts, Pass: pass, Master: master, Step: step, State: state, Target: target, Detail: detail}
}

func TestGroupPasses(t *testing.T) {
	events := []Event{
		ev("1", "", "gw", "engine", "start", "", nil),
		ev("2", "s1", "gw", "pass", "start", "", map[string]string{"kind": "startup"}),
		ev("3", "s1", "gw", "pass", "ok", "", nil),
		ev("4", "r1", "gw", "pass", "start", "", map[string]string{"kind": "restart"}),
		ev("5", "r1", "gw", "recreate", "error", "qBit", nil),
		ev("6", "r1", "gw", "pass", "ok", "", nil),
		ev("7", "r2", "gw", "pass", "start", "", map[string]string{"kind": "restart"}),
		ev("8", "", "", "engine", "start", "", nil),
		ev("9", "r3", "gw-b", "pass", "start", "", map[string]string{"kind": "restart"}),
		ev("10", "r3", "gw-b", "health_wait", "start", "", nil),
	}
	p := GroupPasses(events, 10)
	want := []string{"s1 ok", "r1 error", "r2 interrupted", "r3 running"}
	if len(p) != len(want) {
		t.Fatalf("got %d passes", len(p))
	}
	for i, w := range want {
		if got := p[i].ID + " " + p[i].State; got != w {
			t.Errorf("pass %d: %q, want %q", i, got, w)
		}
	}
	if p[3].Kind != "restart" || len(p[3].Steps) != 2 {
		t.Errorf("r3: %+v", p[3])
	}
	if got := GroupPasses(events, 2); len(got) != 2 || got[0].ID != "r2" {
		t.Errorf("limit: %+v", got)
	}
}
