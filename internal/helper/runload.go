package helper

import (
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/daintreehq/spotexec/internal/protocol"
)

// How busy the VM was while a command ran (#354). A command that times out
// on a VM running at several times its CPUs most likely ran slowly rather
// than hung, so the result says how loaded the VM was: its load average
// and CPU and memory pressure, sampled from the command's start to its
// exit.

var (
	// loadSampleEvery is how often a running command's VM load is sampled.
	loadSampleEvery = 5 * time.Second
	// readProcFile reads a /proc or /sys file (a variable for tests).
	readProcFile = os.ReadFile
)

// loadSample is one reading of the VM's load: the 1-minute load average,
// and the cumulative stall times (microseconds) of CPU PSI "some" and
// memory PSI "full". ok flags say which were read.
type loadSample struct {
	at      time.Time
	load    float64
	loadOK  bool
	cpuSome uint64
	cpuOK   bool
	memFull uint64
	memOK   bool
}

// readLoadSample reads the VM's load now.
func readLoadSample(now time.Time) loadSample {
	s := loadSample{at: now}
	if b, err := readProcFile("/proc/loadavg"); err == nil {
		s.load, s.loadOK = parseLoadAvg(string(b))
	}
	if b, err := readProcFile("/proc/pressure/cpu"); err == nil {
		s.cpuSome, s.cpuOK = psiTotal(string(b), "some")
	}
	if b, err := readProcFile("/proc/pressure/memory"); err == nil {
		s.memFull, s.memOK = psiTotal(string(b), "full")
	}
	return s
}

// parseLoadAvg is /proc/loadavg's 1-minute load average.
func parseLoadAvg(s string) (float64, bool) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// psiTotal is a /proc/pressure line's total stall time (microseconds).
func psiTotal(s, line string) (uint64, bool) {
	for _, l := range strings.Split(s, "\n") {
		if !strings.HasPrefix(l, line+" ") {
			continue
		}
		for _, f := range strings.Fields(l) {
			if v, ok := strings.CutPrefix(f, "total="); ok {
				n, err := strconv.ParseUint(v, 10, 64)
				return n, err == nil
			}
		}
	}
	return 0, false
}

// psiShare accumulates one PSI counter's stall time between samples, as
// a share of the time between them.
type psiShare struct {
	last     uint64
	lastAt   time.Time
	have     bool          // last is a baseline
	stalled  time.Duration // summed over valid intervals
	measured time.Duration
	peak     float64 // highest interval share, percent
}

func (p *psiShare) add(at time.Time, total uint64, ok bool) {
	if !ok {
		p.have = false // the next good reading starts a new baseline
		return
	}
	if p.have && total >= p.last && at.After(p.lastAt) {
		dt := at.Sub(p.lastAt)
		st := time.Duration(total-p.last) * time.Microsecond
		p.stalled += st
		p.measured += dt
		p.peak = max(p.peak, min(100*float64(st)/float64(dt), 100))
	}
	// A counter that went backwards (reset) starts a new baseline too.
	p.last, p.lastAt, p.have = total, at, true
}

// result is the mean and peak share (percent), or nils when no interval
// was measured, and how long was measured.
func (p *psiShare) result() (mean, peak *float64, measured time.Duration) {
	if p.measured <= 0 {
		return nil, nil, 0
	}
	m := round2(min(100*float64(p.stalled)/float64(p.measured), 100))
	k := round2(p.peak)
	return &m, &k, p.measured
}

// loadAgg summarizes a command's load samples.
type loadAgg struct {
	n           int
	sum, peak   float64
	first, last time.Time
	cpu, mem    psiShare
}

func (a *loadAgg) add(s loadSample) {
	if s.loadOK {
		if a.n == 0 {
			a.first = s.at
		}
		a.n++
		a.sum += s.load
		a.peak = max(a.peak, s.load)
		a.last = s.at
	}
	a.cpu.add(s.at, s.cpuSome, s.cpuOK)
	a.mem.add(s.at, s.memFull, s.memOK)
}

// result is the summary for the protocol, or nil when the load average
// was never read.
func (a *loadAgg) result(vcpus, share int) *protocol.RunResources {
	if a.n == 0 {
		return nil
	}
	r := &protocol.RunResources{
		VCPUs: vcpus, CPUsShare: share,
		LoadAvgMean: round2(a.sum / float64(a.n)), LoadAvgPeak: round2(a.peak),
		SampledMS: a.last.Sub(a.first).Milliseconds(), Samples: a.n,
	}
	var cpuMeasured time.Duration
	r.CPUPSISomeMean, r.CPUPSISomePeak, cpuMeasured = a.cpu.result()
	r.CPUPSISampledMS = cpuMeasured.Milliseconds()
	r.MemoryPSIFullMean, r.MemoryPSIFullPeak, _ = a.mem.result()
	return r
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// vmCPUs is the VM's online CPUs, which its load average is spread over:
// not the helper's own (an affinity mask can narrow those).
func vmCPUs() int {
	if b, err := readProcFile("/sys/devices/system/cpu/online"); err == nil {
		if cpus, err := parseCPUList(string(b)); err == nil && len(cpus) > 0 {
			return len(cpus)
		}
	}
	return runtime.NumCPU()
}

// watchLoad samples the VM's load from now until the returned stop is
// called, which takes a last sample and returns the summary (nil when the
// load average couldn't be read: not Linux). vcpus and share are the VM's
// CPUs and the job's share of them, recorded with it.
func watchLoad(vcpus, share int) (stop func() *protocol.RunResources) {
	quit, done := make(chan struct{}), make(chan *protocol.RunResources, 1)
	go func() {
		var a loadAgg
		a.add(readLoadSample(time.Now()))
		t := time.NewTicker(loadSampleEvery)
		defer t.Stop()
		for {
			select {
			case <-quit:
				a.add(readLoadSample(time.Now()))
				done <- a.result(vcpus, share)
				return
			case <-t.C:
				a.add(readLoadSample(time.Now()))
			}
		}
	}()
	return func() *protocol.RunResources {
		close(quit)
		return <-done
	}
}
