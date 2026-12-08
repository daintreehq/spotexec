package ui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type bareRep struct {
	Reporter
	got []string
}

func (b *bareRep) Warn(code, format string, args ...any) { b.got = append(b.got, code) }

// A warning's fields reach its NDJSON event, on stderr in JSON mode and in
// the events file otherwise, without replacing its code or message; a
// reporter that can't carry them still gets the warning.
func TestWarnFields(t *testing.T) {
	events := filepath.Join(t.TempDir(), "events.ndjson")
	for _, mode := range []Mode{ModeJSON, ModePlain, ModeQuiet, ModePretty} {
		out := filepath.Join(t.TempDir(), "stderr")
		w, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := New(mode, w, events)
		if err != nil {
			t.Fatal(err)
		}
		WarnFields(rep, "TIMEOUT", map[string]any{"contended": true, "code": "NOT_IT", "message": "not it"}, "command exceeded %s", "15m0s")
		w.Close()
	}
	b, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 4 { // one per mode
		t.Fatalf("events file:\n%s", b)
	}
	for _, l := range lines {
		var ev map[string]any
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatal(err)
		}
		if ev["event"] != "warning" || ev["code"] != "TIMEOUT" || ev["message"] != "command exceeded 15m0s" || ev["contended"] != true {
			t.Errorf("event: %s", l)
		}
	}
	b2 := &bareRep{}
	WarnFields(b2, "TIMEOUT", map[string]any{"contended": true}, "x")
	if len(b2.got) != 1 || b2.got[0] != "TIMEOUT" {
		t.Errorf("fallback: %v", b2.got)
	}
}
