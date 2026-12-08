package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func f64(v float64) *float64 { return &v }

// A VM counts as oversubscribed when its mean load was well past its CPUs
// over a long enough window; a command counts as contended only when CPU
// PSI, measured over that window too, shows tasks waiting for a CPU (load
// alone also counts tasks waiting on the disk).
func TestRunResourcesOversubscribed(t *testing.T) {
	busy := RunResources{VCPUs: 8, LoadAvgMean: 28.1, LoadAvgPeak: 31, SampledMS: 900_000, Samples: 181, CPUPSISomeMean: f64(64), CPUPSISampledMS: 900_000}
	with := func(f func(r *RunResources)) *RunResources { r := busy; f(&r); return &r }
	const note = "load 28.1 on 8 vCPUs (3.5×)"
	for _, c := range []struct {
		name      string
		r         *RunResources
		note      string
		contended bool
	}{
		{"unmeasured", nil, "", false},
		{"busy", &busy, note, true},
		{"no PSI", with(func(r *RunResources) { r.CPUPSISomeMean, r.CPUPSISampledMS = nil, 0 }), note, false},
		{"waiting on I/O", with(func(r *RunResources) { r.CPUPSISomeMean = f64(9.9) }), note, false},
		{"PSI at the line", with(func(r *RunResources) { r.CPUPSISomeMean = f64(10) }), note, true},
		{"PSI over a moment only", with(func(r *RunResources) { r.CPUPSISampledMS = 9_999 }), note, false},
		{"PSI over a sliver of the run", with(func(r *RunResources) { r.CPUPSISampledMS = 10_000 }), note, false},
		{"PSI over half the run", with(func(r *RunResources) { r.CPUPSISampledMS = 450_000 }), note, true},
		{"PSI just under half", with(func(r *RunResources) { r.CPUPSISampledMS = 449_999 }), note, false},
		{"PSI window at the line", with(func(r *RunResources) { r.SampledMS, r.CPUPSISampledMS = 20_000, 10_000 }), note, true},
		{"two samples", with(func(r *RunResources) { r.Samples = 2 }), note, true},
		{"just under", &RunResources{VCPUs: 8, LoadAvgMean: 11.99, SampledMS: 60_000, Samples: 13}, "", false},
		{"at the line", &RunResources{VCPUs: 8, LoadAvgMean: 12, SampledMS: 60_000, Samples: 13}, "load 12.0 on 8 vCPUs (1.5×)", false},
		{"one vCPU", &RunResources{VCPUs: 1, LoadAvgMean: 4, SampledMS: 60_000, Samples: 13}, "load 4.0 on 1 vCPU (4.0×)", false},
		{"too short", with(func(r *RunResources) { r.SampledMS = 9_999 }), "", false},
		{"window at the line", with(func(r *RunResources) { r.SampledMS = 10_000 }), note, true},
		{"one sample", with(func(r *RunResources) { r.Samples = 1 }), "", false},
		{"CPUs unknown", with(func(r *RunResources) { r.VCPUs = 0 }), "", false},
	} {
		if got := c.r.LoadNote(); got != c.note {
			t.Errorf("%s: LoadNote %q, want %q", c.name, got, c.note)
		}
		if got := c.r.Oversubscribed(); got != (c.note != "") {
			t.Errorf("%s: Oversubscribed %v", c.name, got)
		}
		if got := c.r.Contended(); got != c.contended {
			t.Errorf("%s: Contended %v, want %v", c.name, got, c.contended)
		}
	}
}

// Resources travel in the result; an older helper's result has none, and
// a measured zero survives the trip.
func TestResultResourcesJSON(t *testing.T) {
	var old Result
	if err := json.Unmarshal([]byte(`{"exit_code":124,"timed_out":true}`), &old); err != nil || old.Resources != nil {
		t.Fatalf("an older helper's result: %+v, %v", old.Resources, err)
	}
	b, _ := json.Marshal(Result{ExitCode: 0})
	if strings.Contains(string(b), "resources") {
		t.Fatalf("unmeasured result carries resources: %s", b)
	}
	in := Result{Resources: &RunResources{VCPUs: 4, CPUsShare: 1, LoadAvgMean: 2.5, LoadAvgPeak: 3, CPUPSISomeMean: f64(0), CPUPSISomePeak: f64(7.5), CPUPSISampledMS: 4000, SampledMS: 5000, Samples: 2}}
	b, _ = json.Marshal(in)
	var out Result
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	r := out.Resources
	if r == nil || r.VCPUs != 4 || r.CPUsShare != 1 || r.LoadAvgMean != 2.5 || r.CPUPSISomeMean == nil || *r.CPUPSISomeMean != 0 ||
		r.CPUPSISomePeak == nil || *r.CPUPSISomePeak != 7.5 || r.CPUPSISampledMS != 4000 || r.MemoryPSIFullMean != nil || r.Samples != 2 || r.SampledMS != 5000 || r.LoadAvgPeak != 3 {
		t.Fatalf("round trip: %s -> %+v", b, r)
	}
}
