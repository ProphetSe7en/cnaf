package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cnaf/internal/core"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state.json")
	os.WriteFile(state, []byte(`{"pid":1,"updated":"x","masters":["gw"],"settings":{"MASTER_CONTAINER":{"value":"gw","source":"env"},"RESTART_WAIT_TIME":{"value":"15","source":"default"}}}`), 0o644)
	return &Server{
		Paths:        core.Paths{State: state, Events: filepath.Join(dir, "events.jsonl")},
		SettingsPath: filepath.Join(dir, "settings.conf"),
		ReloadFlag:   filepath.Join(dir, "run", "reload"),
		UIConfigPath: filepath.Join(dir, "ui.json"),
	}
}

func put(s *Server, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPut, "/api/settings/engine", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.handlePutEngineSettings(w, r)
	return w
}

func TestPutEngineSettings(t *testing.T) {
	s := testServer(t)

	if w := put(s, `{"RESTART_WAIT_TIME":"30"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"reload":true`) {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(s.SettingsPath); !strings.Contains(string(b), "RESTART_WAIT_TIME=30\n") {
		t.Fatalf("file: %q", b)
	}
	if _, err := os.Stat(s.ReloadFlag); err != nil {
		t.Fatal("reload flag not raised")
	}
	os.Remove(s.ReloadFlag)

	// Same value again: nothing to do, no reload.
	if w := put(s, `{"RESTART_WAIT_TIME":"30"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"reload":false`) {
		t.Fatalf("no-op: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(s.ReloadFlag); err == nil {
		t.Fatal("reload raised for a no-op")
	}

	// Locked by env: sending the effective value back is fine, a change is not.
	if w := put(s, `{"MASTER_CONTAINER":"gw","RESTART_WAIT_TIME":"30"}`); w.Code != 200 {
		t.Fatalf("locked unchanged: %d %s", w.Code, w.Body)
	}
	if w := put(s, `{"MASTER_CONTAINER":"other"}`); w.Code != 403 {
		t.Fatalf("locked change: %d %s", w.Code, w.Body)
	}

	// Invalid values and unknown keys are refused, the file is untouched.
	for _, body := range []string{
		`{"RESTART_WAIT_TIME":"abc"}`,
		`{"WEB_UI":"false"}`,
		`{"FIX_STALE_ON_START":"yes"}`,
		`{"RESTART_WAIT_TIME":"1\nMASTER_CONTAINER=x"}`,
		`not json`,
	} {
		if w := put(s, body); w.Code != 400 {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if b, _ := os.ReadFile(s.SettingsPath); strings.Count(string(b), "=") != 1 {
		t.Fatalf("file changed by refused saves: %q", b)
	}

	// Empty value removes the UI's value.
	if w := put(s, `{"RESTART_WAIT_TIME":""}`); w.Code != 200 {
		t.Fatalf("clear: %d", w.Code)
	}
	if b, _ := os.ReadFile(s.SettingsPath); strings.Contains(string(b), "RESTART_WAIT_TIME") {
		t.Fatalf("not cleared: %q", b)
	}
}

func TestTailerFollowsAppendAndRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	os.WriteFile(p, []byte("old 1\nold 2\n"), 0o644)
	tl := &tailer{path: p}
	tl.skipToEnd()
	if got := tl.read(); len(got) != 0 {
		t.Fatalf("existing lines sent: %q", got)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("new 1\nnew 2 part")
	f.Close()
	if got := tl.read(); len(got) != 1 || string(got[0]) != "new 1" {
		t.Fatalf("append: %q", got)
	}
	f, _ = os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("ial\n")
	f.Close()
	if got := tl.read(); len(got) != 1 || string(got[0]) != "new 2 partial" {
		t.Fatalf("partial: %q", got)
	}
	// Rotation the engine's way: tail to a new file, mv over.
	os.WriteFile(p+".tmp", []byte("new 1\nnew 2 partial\n"), 0o644)
	os.Rename(p+".tmp", p)
	if got := tl.read(); len(got) != 0 {
		t.Fatalf("rotation resent lines: %q", got)
	}
	f, _ = os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("after\n")
	f.Close()
	if got := tl.read(); len(got) != 1 || string(got[0]) != "after" {
		t.Fatalf("after rotation: %q", got)
	}
}

func TestTailerKeepsLinesWrittenBeforeTrim(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	write := func(name, s string) { os.WriteFile(name, []byte(s), 0o644) }
	appendTo := func(s string) {
		f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString(s)
		f.Close()
	}
	write(p, "l1 10:00\nl2 10:01\n")
	tl := &tailer{path: p}
	tl.skipToEnd()
	appendTo("l3 10:02\n")
	if got := tl.read(); len(got) != 1 || string(got[0]) != "l3 10:02" {
		t.Fatalf("append: %q", got)
	}
	// The pass ends and the engine trims in the same second: l4 and l5 are
	// written, then the file is cut to its last three lines, twice.
	appendTo("l4 10:03\nl5 10:04\n")
	write(p+".tmp", "l3 10:02\nl4 10:03\nl5 10:04\n")
	os.Rename(p+".tmp", p)
	appendTo("l6 10:05\n")
	write(p+".tmp", "l4 10:03\nl5 10:04\nl6 10:05\n")
	os.Rename(p+".tmp", p)
	got := tl.read()
	want := []string{"l4 10:03", "l5 10:04", "l6 10:05"}
	if len(got) != len(want) {
		t.Fatalf("after trims: %q", got)
	}
	for i := range want {
		if string(got[i]) != want[i] {
			t.Fatalf("after trims: %q", got)
		}
	}
	// A different file altogether is read from the start.
	write(p+".tmp", "fresh\n")
	os.Rename(p+".tmp", p)
	if got := tl.read(); len(got) != 1 || string(got[0]) != "fresh" {
		t.Fatalf("new file: %q", got)
	}
}
