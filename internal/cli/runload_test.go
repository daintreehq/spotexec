package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daintreehq/spotexec/internal/client"
	"github.com/daintreehq/spotexec/internal/protocol"
	"github.com/daintreehq/spotexec/internal/ui"
)

func busyVM() *protocol.RunResources {
	psi := 64.0
	return &protocol.RunResources{VCPUs: 8, CPUsShare: 2, LoadAvgMean: 28.1, LoadAvgPeak: 31, CPUPSISomeMean: &psi, SampledMS: 900_000, Samples: 181}
}

// A part's lines name an oversubscribed VM, passed or not; a quiet one
// isn't mentioned.
func TestPartLinesNameAnOversubscribedVM(t *testing.T) {
	pt := taskPart{name: "unit", label: "unit 1/2", shard: 1, shards: 2}
	o := partOutcome{part: pt, status: partPassed, took: 90 * time.Second, runner: "aws", slot: 3, load: busyVM()}
	if got := o.doneLine(0); got != "unit 1/2 · 1m30s on aws#3 · VM load 28.1 on 8 vCPUs (3.5×)" {
		t.Errorf("done: %q", got)
	}
	o.status, o.code = partFailed, 124
	if got := o.doneLine(0); got != "unit 1/2 · 1m30s on aws#3 · VM load 28.1 on 8 vCPUs (3.5×) · exit 124" {
		t.Errorf("done, failed: %q", got)
	}
	if got := o.recapLine(); got != "unit 1/2 · failed · 1m30s on aws#3 · VM load 28.1 on 8 vCPUs (3.5×) · exit 124" {
		t.Errorf("recap: %q", got)
	}
	o.load = &protocol.RunResources{VCPUs: 8, LoadAvgMean: 4, SampledMS: 90_000, Samples: 19}
	if got := o.recapLine(); got != "unit 1/2 · failed · 1m30s on aws#3 · exit 124" {
		t.Errorf("quiet VM: %q", got)
	}
}

// Every part that ran remotely records how busy its VM was; one that ran
// here records nothing.
func TestRecordKeepsResources(t *testing.T) {
	state := t.TempDir()
	t.Setenv("SPOTEXEC_STATE_DIR", state)
	r := newRecorder(&client.Workspace{Root: "/w"}, "unit", nil)
	r.now = fixedClock()
	base, _ := ui.New(ui.ModeQuiet, os.Stderr, "")
	p1, _ := r.part(base, "unit 1/2", "go test", "go test")
	p2, _ := r.part(base, "unit 2/2", "go test", "go test")
	r.end(p1, client.Result{Runner: "aws", Slot: 1, TimedOut: true, ExitCode: 124, Resources: busyVM()}, nil, 124, partFailed, false)
	r.end(p2, client.Result{Resources: busyVM()}, nil, 0, partPassed, true)
	r.finish(124)
	recs, raw := records(t, state)
	if len(recs) != 1 {
		t.Fatalf("records: %d", len(recs))
	}
	got := recs[0].Parts[0].Resources
	if got == nil || got.VCPUs != 8 || got.CPUsShare != 2 || got.LoadAvgMean != 28.1 || got.LoadAvgPeak != 31 || got.CPUPSISomeMean == nil || *got.CPUPSISomeMean != 64 {
		t.Errorf("resources: %+v", got)
	}
	if recs[0].Parts[1].Resources != nil {
		t.Errorf("a local part has resources: %+v", recs[0].Parts[1].Resources)
	}
	for _, k := range []string{`"load_avg_mean": 28.1`, `"cpus_share": 2`, `"cpu_psi_some_mean": 64`} {
		if !strings.Contains(raw[0], k) {
			t.Errorf("record lacks %s:\n%s", k, raw[0])
		}
	}
}

// The wrappers a run's reporter goes through pass a warning's fields on to
// the events, and the record still keeps the warning.
func TestWarningFieldsSurviveTheReporterStack(t *testing.T) {
	state := t.TempDir()
	t.Setenv("SPOTEXEC_STATE_DIR", state)
	out := filepath.Join(t.TempDir(), "stderr")
	w, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := ui.New(ui.ModeJSON, w, "")
	r := newRecorder(&client.Workspace{Root: "/w"}, "unit", nil)
	var stack ui.Reporter = stdinReporter{Reporter: base, n: &stdinNotice{}}
	stack = watchReporter{Reporter: stack, watch: &notFoundWatch{}}
	stack = &taskReporter{Reporter: stack, task: "unit", mu: &sync.Mutex{}}
	p, stack := r.part(stack, "unit 1/2", "go test", "go test")
	ui.WarnFields(stack, "TIMEOUT", map[string]any{"contended": true}, "command exceeded %s", "15m0s")
	w.Close()
	b, _ := os.ReadFile(out)
	var ev map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(b))), &ev); err != nil || ev["code"] != "TIMEOUT" || ev["contended"] != true {
		t.Fatalf("event: %s (%v)", b, err)
	}
	if !hasWarning(p.Warnings, "TIMEOUT") {
		t.Errorf("record warnings: %+v", p.Warnings)
	}
}
