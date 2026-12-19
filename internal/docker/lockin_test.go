package docker

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The UI must never change anything in Docker. These tests lock that in:
// a later change that adds a write call fails here, not in production.

func TestOnlyGetInPackage(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	methods := regexp.MustCompile(`http\.Method(Post|Put|Delete|Patch|Head|Options|Connect|Trace)|"(POST|PUT|DELETE|PATCH)"`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := methods.Find(b); m != nil {
			t.Errorf("%s uses %s: the Docker client must only GET", f, m)
		}
	}
}

func TestAllowedPaths(t *testing.T) {
	allowed := []string{
		"/_ping",
		"/events",
		"/containers/json",
		"/containers/vpn-gateway/json",
		"/containers/0123456789ab/json",
	}
	for _, p := range allowed {
		if !isAllowed(p) {
			t.Errorf("%q should be allowed", p)
		}
	}
	denied := []string{
		"/containers/create",
		"/containers/x/start",
		"/containers/x/stop",
		"/containers/x/kill",
		"/containers/x/rename",
		"/containers/x",
		"/containers/x/exec",
		"/containers/x/json/../start",
		"/containers/../json",
		"/containers/-x/json",
		"/containers/x y/json",
		"/exec/abc/start",
		"/images/create",
		"/volumes",
		"/info",
		"/events/x",
		"/containers/json/x",
		"",
	}
	for _, p := range denied {
		if isAllowed(p) {
			t.Errorf("%q must not be allowed", p)
		}
	}
}
