package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemplate(t *testing.T, dir, name, network, extra string) {
	t.Helper()
	x := fmt.Sprintf("<?xml version=\"1.0\"?>\n<Container version=\"2\"><Name>%s</Name><Network>%s</Network><ExtraParams>%s</ExtraParams></Container>", name, network, extra)
	if err := os.WriteFile(filepath.Join(dir, "my-"+name+".xml"), []byte(x), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The same rule as the engine after issue #8: the master must be named
// exactly, so vpn-gateway never claims vpn-gateway-dev's containers.
func TestTemplateTargetsExactName(t *testing.T) {
	dir := t.TempDir()
	writeTemplate(t, dir, "a", "container:vpn-gateway", "")
	writeTemplate(t, dir, "b", "container:vpn-gateway-dev", "")
	writeTemplate(t, dir, "c", "none", "--net='container:vpn-gateway' --health-cmd=true")
	writeTemplate(t, dir, "d", "none", `--network="container:vpn-gateway"`)
	writeTemplate(t, dir, "e", "bridge", "--label=container:vpn-gateway-x")
	cases := map[string]bool{"a": true, "b": false, "c": true, "d": true, "e": false, "missing": false}
	for name, want := range cases {
		if got := templateTargets(dir, name, "vpn-gateway"); got != want {
			t.Errorf("templateTargets(%s) = %v, want %v", name, got, want)
		}
	}
	if !templateTargets(dir, "b", "vpn-gateway-dev") {
		t.Error("b should belong to vpn-gateway-dev")
	}
}

func TestTailLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	var b strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	os.WriteFile(p, []byte(b.String()), 0o644)
	got, err := TailLines(p, 3)
	if err != nil || strings.Join(got, ",") != "line 98,line 99,line 100" {
		t.Fatalf("got %v, %v", got, err)
	}
	got, err = TailLines(filepath.Join(t.TempDir(), "none"), 3)
	if err != nil || len(got) != 0 {
		t.Fatalf("missing file: got %v, %v", got, err)
	}
}

func TestReadEventsSkipsDamagedLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "events.jsonl")
	os.WriteFile(p, []byte(`{"ts":"t1","pass":"p","master":"m","step":"pass","state":"start","target":"","detail":{}}
{"ts":"t2","pass":"p","mas
{"ts":"t3","pass":"p","master":"m","step":"recreate","state":"ok","target":"qBit","detail":{"running":"true"}}
`), 0o644)
	ev, err := ReadEvents(p, 10)
	if err != nil || len(ev) != 2 || ev[1].Target != "qBit" || ev[1].Detail["running"] != "true" {
		t.Fatalf("got %+v, %v", ev, err)
	}
}
