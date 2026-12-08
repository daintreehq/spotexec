package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daintreehq/spotexec/internal/protocol"
	"github.com/daintreehq/spotexec/internal/ui"
)

// A timeout on an oversubscribed VM says so in its warning and marks its
// event contended; any other timeout reads as before.
func TestTimeoutWarning(t *testing.T) {
	psi := 64.0
	busy := &protocol.RunResources{VCPUs: 8, LoadAvgMean: 28.1, LoadAvgPeak: 31, CPUPSISomeMean: &psi, CPUPSISampledMS: 900_000, SampledMS: 900_000, Samples: 181}
	low := 2.0
	disk := &protocol.RunResources{VCPUs: 8, LoadAvgMean: 28.1, LoadAvgPeak: 31, CPUPSISomeMean: &low, CPUPSISampledMS: 900_000, SampledMS: 900_000, Samples: 181}
	quiet := &protocol.RunResources{VCPUs: 8, LoadAvgMean: 6, SampledMS: 900_000, Samples: 181}
	for _, c := range []struct {
		name      string
		r         *protocol.RunResources
		message   string
		contended bool
	}{
		{"contended", busy, "command exceeded 15m0s and was terminated (raise with --timeout); the VM averaged load 28.1 on 8 vCPUs (3.5×) while it ran, with tasks waiting for a CPU 64% of the time, so it likely ran far slower than usual", true},
		{"loaded by the disk", disk, "command exceeded 15m0s and was terminated (raise with --timeout); the VM averaged load 28.1 on 8 vCPUs (3.5×) while it ran", false},
		{"no PSI", &protocol.RunResources{VCPUs: 8, LoadAvgMean: 28.1, SampledMS: 900_000, Samples: 181}, "command exceeded 15m0s and was terminated (raise with --timeout); the VM averaged load 28.1 on 8 vCPUs (3.5×) while it ran", false},
		{"quiet VM", quiet, "command exceeded 15m0s and was terminated (raise with --timeout)", false},
		{"unmeasured", nil, "command exceeded 15m0s and was terminated (raise with --timeout)", false},
	} {
		out := filepath.Join(t.TempDir(), "stderr")
		w, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		rep, _ := ui.New(ui.ModeJSON, w, "")
		timeoutWarning(rep, 15*time.Minute, c.r)
		w.Close()
		b, _ := os.ReadFile(out)
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(string(b))), &ev); err != nil {
			t.Fatalf("%s: %s", c.name, b)
		}
		_, has := ev["contended"]
		if ev["code"] != "TIMEOUT" || ev["message"] != c.message || has != c.contended || (has && ev["contended"] != true) {
			t.Errorf("%s: %s", c.name, b)
		}
	}
}
