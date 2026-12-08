package helper

import (
	"errors"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daintreehq/spotexec/internal/protocol"
)

func TestParseLoadAvgAndPSI(t *testing.T) {
	if v, ok := parseLoadAvg("28.13 20.01 9.50 30/1200 4242\n"); !ok || v != 28.13 {
		t.Errorf("loadavg: %v %v", v, ok)
	}
	for _, bad := range []string{"", "x 1 2", "-1 0 0", "NaN 0 0", "+Inf 0 0"} {
		if _, ok := parseLoadAvg(bad); ok {
			t.Errorf("loadavg %q parsed", bad)
		}
	}
	psi := "some avg10=1.00 avg60=2.00 avg300=3.00 total=123456\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=789\n"
	if v, ok := psiTotal(psi, "some"); !ok || v != 123456 {
		t.Errorf("some: %v %v", v, ok)
	}
	if v, ok := psiTotal(psi, "full"); !ok || v != 789 {
		t.Errorf("full: %v %v", v, ok)
	}
	// An older kernel's /proc/pressure/cpu has no "full" line.
	if _, ok := psiTotal("some avg10=0 avg60=0 avg300=0 total=1\n", "full"); ok {
		t.Error("missing line parsed")
	}
	if _, ok := psiTotal("some avg10=0 total=x\n", "some"); ok {
		t.Error("bad total parsed")
	}
}

// The summary averages the load samples and takes their peak; PSI shares
// are stall time over the time measured, skipping an interval whose read
// failed or whose counter went backwards.
func TestLoadAgg(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	var a loadAgg
	a.add(loadSample{at: at(0), load: 10, loadOK: true, cpuSome: 0, cpuOK: true, memFull: 0, memOK: true})
	// 5s with 2.5s of CPU stall: 50%.
	a.add(loadSample{at: at(5), load: 30, loadOK: true, cpuSome: 2_500_000, cpuOK: true, memFull: 0, memOK: true})
	// The CPU file couldn't be read: no interval, a new baseline next.
	a.add(loadSample{at: at(10), load: 20, loadOK: true, memFull: 0, memOK: true})
	// From the new baseline, 5s with 0.5s stalled: 10%.
	a.add(loadSample{at: at(15), load: 20, loadOK: true, cpuSome: 9_000_000, cpuOK: true, memOK: false})
	a.add(loadSample{at: at(20), load: 20, loadOK: true, cpuSome: 9_500_000, cpuOK: true, memOK: false})
	// A counter reset: no interval, and a later sample with no load average.
	a.add(loadSample{at: at(25), cpuSome: 100, cpuOK: true})
	r := a.result(8, 2)
	if r == nil {
		t.Fatal("no summary")
	}
	if r.VCPUs != 8 || r.CPUsShare != 2 || r.Samples != 5 || r.SampledMS != 20_000 || r.LoadAvgMean != 20 || r.LoadAvgPeak != 30 {
		t.Errorf("load: %+v", r)
	}
	// 3s stalled over 10s measured; the peak interval 50%.
	if r.CPUPSISomeMean == nil || *r.CPUPSISomeMean != 30 || *r.CPUPSISomePeak != 50 || r.CPUPSISampledMS != 10_000 {
		t.Errorf("cpu psi: %v %v over %d ms", r.CPUPSISomeMean, r.CPUPSISomePeak, r.CPUPSISampledMS)
	}
	// Memory was read at 0s, 5s and 10s: a measured zero.
	if r.MemoryPSIFullMean == nil || *r.MemoryPSIFullMean != 0 || *r.MemoryPSIFullPeak != 0 {
		t.Errorf("memory psi: %v %v", r.MemoryPSIFullMean, r.MemoryPSIFullPeak)
	}

	// The mean weighs each interval by its length: 2s fully stalled and 8s
	// not at all is 20%, not the 50% of averaging the two.
	var w loadAgg
	w.add(loadSample{at: at(0), load: 1, loadOK: true, cpuSome: 0, cpuOK: true})
	w.add(loadSample{at: at(2), load: 1, loadOK: true, cpuSome: 2_000_000, cpuOK: true})
	w.add(loadSample{at: at(10), load: 1, loadOK: true, cpuSome: 2_000_000, cpuOK: true})
	if r := w.result(1, 1); r.CPUPSISomeMean == nil || *r.CPUPSISomeMean != 20 || *r.CPUPSISomePeak != 100 {
		t.Errorf("weighted: %v %v", r.CPUPSISomeMean, r.CPUPSISomePeak)
	}

	// Nothing readable (not Linux): no summary at all.
	var none loadAgg
	none.add(loadSample{at: at(0)})
	none.add(loadSample{at: at(5)})
	if r := none.result(8, 1); r != nil {
		t.Errorf("summary without a load average: %+v", r)
	}
	// One read only: no PSI interval, the load kept.
	var one loadAgg
	one.add(loadSample{at: at(0), load: 3, loadOK: true, cpuOK: true})
	if r := one.result(4, 1); r == nil || r.Samples != 1 || r.SampledMS != 0 || r.CPUPSISomeMean != nil {
		t.Errorf("one sample: %+v", r)
	}
}

// fakeProc makes the sampler read fixed /proc contents (load 16, no CPU
// stall), counting the load reads.
func fakeProc(t *testing.T) *atomic.Int64 {
	t.Helper()
	oldRead, oldEvery := readProcFile, loadSampleEvery
	t.Cleanup(func() { readProcFile, loadSampleEvery = oldRead, oldEvery })
	var reads atomic.Int64
	readProcFile = func(name string) ([]byte, error) {
		switch name {
		case "/proc/loadavg":
			reads.Add(1)
			return []byte("16.00 8.00 4.00 1/1 1\n"), nil
		case "/proc/pressure/cpu":
			return []byte("some avg10=0 avg60=0 avg300=0 total=0\n"), nil
		}
		return nil, os.ErrNotExist
	}
	return &reads
}

// The sampler reads at its start, on every tick and at its stop, and its
// goroutine ends with the stop.
func TestWatchLoad(t *testing.T) {
	reads := fakeProc(t)
	loadSampleEvery = 20 * time.Millisecond
	stop, stopped := watchLoad(8, 2), false
	t.Cleanup(func() {
		if !stopped { // a failed test still ends the sampler before the fakes go
			stop()
		}
	})
	for deadline := time.Now().Add(10 * time.Second); reads.Load() < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the sampler never ticked")
		}
	}
	before := reads.Load()
	r, stopped := stop(), true
	n := reads.Load()
	if n <= before {
		t.Fatal("no sample at the stop")
	}
	if r == nil || r.LoadAvgMean != 16 || r.VCPUs != 8 || r.CPUsShare != 2 || int64(r.Samples) != n || n < 3 {
		t.Fatalf("summary %+v after %d reads", r, n)
	}
	if r.CPUPSISomeMean == nil || *r.CPUPSISomeMean != 0 || r.MemoryPSIFullMean != nil {
		t.Errorf("psi: %+v", r)
	}
	time.Sleep(60 * time.Millisecond)
	if reads.Load() != n {
		t.Fatal("the sampler kept reading after its stop")
	}
	readProcFile = func(string) ([]byte, error) { return nil, errors.New("no /proc") }
	if r := watchLoad(8, 1)(); r != nil {
		t.Fatalf("summary without /proc: %+v", r)
	}
}

// The VM's CPUs are its online ones, whatever the helper's own affinity.
func TestVMCPUs(t *testing.T) {
	old := readProcFile
	t.Cleanup(func() { readProcFile = old })
	readProcFile = func(name string) ([]byte, error) {
		if name == "/sys/devices/system/cpu/online" {
			return []byte("0-5,8-9\n"), nil
		}
		return nil, os.ErrNotExist
	}
	if n := vmCPUs(); n != 8 {
		t.Errorf("vmCPUs %d, want 8", n)
	}
	readProcFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	if n := vmCPUs(); n != runtime.NumCPU() {
		t.Errorf("without the list: %d", n)
	}
}

// The command's result carries the VM's load, sampled over the command
// only: never the [setup] run, and nothing for a command that didn't start.
func TestExecMeasuresTheCommandsLoad(t *testing.T) {
	reads := fakeProc(t)
	loadSampleEvery = time.Hour
	o, _ := runExec(t, protocol.Exec{Shell: `true`}, "")
	if r := o.res.Resources; r == nil || r.LoadAvgMean != 16 || r.VCPUs <= 0 || r.CPUsShare <= 0 || r.Samples != 2 {
		t.Fatalf("resources: %+v", r)
	}
	if reads.Load() != 2 {
		t.Fatalf("%d reads for one command", reads.Load())
	}
	reads.Store(0)
	o, _ = runExec(t, protocol.Exec{SetupRun: `true`, Shell: `true`}, "")
	if o.res.Resources == nil || reads.Load() != 2 {
		t.Fatalf("with a setup: %d reads, resources %+v", reads.Load(), o.res.Resources)
	}
	reads.Store(0)
	o, _ = runExec(t, protocol.Exec{SetupRun: `exit 3`, Shell: `true`}, "")
	if !o.res.SetupFailed || o.res.Resources != nil || reads.Load() != 0 {
		t.Fatalf("a failed setup measured: %d reads, resources %+v", reads.Load(), o.res.Resources)
	}
}
