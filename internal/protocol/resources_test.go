package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func f64(v float64) *float64 { return &v }

// A VM counts as oversubscribed when its mean load was well past its CPUs
// over a long enough window, unless CPU PSI shows tasks rarely waited for
// a CPU (the load then came from tasks waiting on I/O).
func TestRunResourcesOversubscribed(t *testing.T) {
	busy := RunResources{VCPUs: 8, LoadAvgMean: 28.1, LoadAvgPeak: 31, SampledMS: 900_000, Samples: 181, CPUPSISomeMean: f64(64)}
	for _, c := range []struct {
		name string
		r    *RunResources
		want string
	}{
		{"unmeasured", nil, ""},
		{"busy", &busy, "load 28.1 on 8 vCPUs (3.5×)"},
		{"no PSI", func() *RunResources { r := busy; r.CPUPSISomeMean = nil; return &r }(), "load 28.1 on 8 vCPUs (3.5×)"},
		{"waiting on I/O", func() *RunResources { r := busy; r.CPUPSISomeMean = f64(9.9); return &r }(), ""},
		{"PSI at the line", func() *RunResources { r := busy; r.CPUPSISomeMean = f64(10); return &r }(), "load 28.1 on 8 vCPUs (3.5×)"},
		{"just under", &RunResources{VCPUs: 8, LoadAvgMean: 11.99, SampledMS: 60_000, Samples: 13}, ""},
		{"at the line", &RunResources{VCPUs: 8, LoadAvgMean: 12, SampledMS: 60_000, Samples: 13}, "load 12.0 on 8 vCPUs (1.5×)"},
		{"one vCPU", &RunResources{VCPUs: 1, LoadAvgMean: 4, SampledMS: 60_000, Samples: 13}, "load 4.0 on 1 vCPU (4.0×)"},
		{"too short", &RunResources{VCPUs: 8, LoadAvgMean: 40, SampledMS: 9_999, Samples: 3}, ""},
		{"one sample", &RunResources{VCPUs: 8, LoadAvgMean: 40, SampledMS: 60_000, Samples: 1}, ""},
		{"CPUs unknown", &RunResources{LoadAvgMean: 40, SampledMS: 60_000, Samples: 13}, ""},
	} {
		if got := c.r.LoadNote(); got != c.want {
			t.Errorf("%s: LoadNote %q, want %q", c.name, got, c.want)
		}
		if got := c.r.Oversubscribed(); got != (c.want != "") {
			t.Errorf("%s: Oversubscribed %v", c.name, got)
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
	in := Result{Resources: &RunResources{VCPUs: 4, CPUsShare: 1, LoadAvgMean: 2.5, LoadAvgPeak: 3, CPUPSISomeMean: f64(0), CPUPSISomePeak: f64(0), SampledMS: 5000, Samples: 2}}
	b, _ = json.Marshal(in)
	var out Result
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	r := out.Resources
	if r == nil || r.VCPUs != 4 || r.CPUsShare != 1 || r.LoadAvgMean != 2.5 || r.CPUPSISomeMean == nil || *r.CPUPSISomeMean != 0 || r.MemoryPSIFullMean != nil || r.Samples != 2 {
		t.Fatalf("round trip: %s -> %+v", b, r)
	}
}
