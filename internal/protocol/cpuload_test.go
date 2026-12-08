package protocol

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// CPUOver compares load per vCPU with the limit, inclusive; a limit of 0
// (off) or a reading that isn't one never holds anything back.
func TestCPUOver(t *testing.T) {
	for _, c := range []struct {
		load  float64
		cpus  int
		limit float64
		want  bool
	}{
		{30.4, 8, 1.5, true},
		{12, 8, 1.5, true},
		{11.6, 8, 1.5, false},
		{30.4, 8, 0, false},
		{30.4, 0, 1.5, false},
		{math.NaN(), 8, 1.5, false},
		{math.Inf(1), 8, 1.5, false},
		{-1, 8, 1.5, false},
		{30.4, 8, math.NaN(), false},
	} {
		if got := CPUOver(c.load, c.cpus, c.limit); got != c.want {
			t.Errorf("CPUOver(%g, %d, %g) = %v", c.load, c.cpus, c.limit, got)
		}
	}
}

// An older client's acquire (no max_cpu_pressure) turns the gate off, and
// an older helper's busy reply carries no CPU hold.
func TestCPUFieldsAbsentFromOlderPeers(t *testing.T) {
	var a Acquire
	if err := json.Unmarshal([]byte(`{"repo_id":"r","max_slots":2}`), &a); err != nil || a.MaxCPUPressure != 0 {
		t.Fatalf("%+v %v", a, err)
	}
	if out, _ := json.Marshal(Acquire{RepoID: "r", MaxCPUPressure: 1.5}); !strings.Contains(string(out), `"max_cpu_pressure":1.5`) {
		t.Fatalf("acquire sent without its limit: %s", out)
	}
	var b Busy
	if err := json.Unmarshal([]byte(`{"holders":[]}`), &b); err != nil || b.CPU != nil {
		t.Fatalf("%+v %v", b, err)
	}
	out, _ := json.Marshal(Busy{Holders: []Holder{}})
	if string(out) != `{"holders":[]}` {
		t.Fatalf("a busy reply without a CPU hold: %s", out)
	}
	out, _ = json.Marshal(Busy{Holders: []Holder{}, CPU: &CPULoad{Load1: 30.4, CPUs: 8, Limit: 1.5}})
	if string(out) != `{"holders":[],"cpu":{"load1":30.4,"cpus":8,"limit":1.5}}` {
		t.Fatalf("a busy reply with a CPU hold: %s", out)
	}
	if !CPUOver(6, 4, 1.5) || CPUOver(5.9, 4, 1.5) {
		t.Fatal("load per vCPU on 4 vCPUs")
	}
}
