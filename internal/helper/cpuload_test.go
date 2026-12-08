package helper

import (
	"bytes"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daintreehq/spotexec/internal/protocol"
)

// fakeLoad makes the runner report cpus vCPUs and the 1-minute load the
// returned func sets (safe to change while a job waits).
func fakeLoad(t *testing.T, cpus int, load float64) func(float64) {
	t.Helper()
	var bits atomic.Uint64
	bits.Store(math.Float64bits(load))
	oldLoad, oldCPUs := loadAvg, hostCPUs
	loadAvg = func() (float64, bool) { return math.Float64frombits(bits.Load()), true }
	hostCPUs = func() int { return cpus }
	t.Cleanup(func() { loadAvg, hostCPUs = oldLoad, oldCPUs })
	return func(v float64) { bits.Store(math.Float64bits(v)) }
}

// cpuJob asks for a slot of repo r on a four-slot runner at root with a
// CPU limit, without waiting; nil (and the Busy reply) when refused.
func cpuJob(t *testing.T, root string, a protocol.Acquire) (*Session, protocol.Busy) {
	t.Helper()
	s := testSession(t, root)
	out := &syncBuf{}
	s.c = protocol.NewConn(strings.NewReader(""), out)
	a.RepoID, a.MaxSlots = "r", 4
	if err := s.acquire(a); err != nil {
		t.Fatal(err)
	}
	if s.slotLock != nil {
		return s, protocol.Busy{}
	}
	var b protocol.Busy
	in := protocol.NewConn(bytes.NewReader(sent(out)), nil)
	for {
		f, err := in.ReadFrame()
		if err != nil {
			break
		}
		if env, err := protocol.Decode(f); err == nil && env.Type == protocol.TypeBusy {
			_ = env.Unmarshal(&b)
		}
	}
	if len(s.tokens) != 0 {
		t.Fatalf("a refused job holds tokens %d", s.tokenIdx)
	}
	return nil, b
}

// #353: a runner with free slots whose load per vCPU is at or above the
// job's max_cpu_pressure takes no new job beside the ones it holds,
// overflow included, and says why (so the client places it elsewhere or
// scales out); it takes jobs again once its load drops. An idle runner, a
// pull, and a job whose runner turns the gate off are never held back.
func TestAdmissionHeldBackForCPU(t *testing.T) {
	root := t.TempDir()
	setLoad := fakeLoad(t, 8, 30.4)
	hot := protocol.Acquire{MaxCPUPressure: 1.5}
	if s, _ := cpuJob(t, root, hot); s == nil {
		t.Fatal("an idle runner held its first job back for CPU")
	}
	for _, overflow := range []bool{false, true} {
		a := hot
		a.Overflow = overflow
		s, b := cpuJob(t, root, a)
		if s != nil {
			t.Fatalf("overflow=%v: admitted at load 30.4 on 8 vCPUs", overflow)
		}
		if b.CPU == nil || b.CPU.Load1 != 30.4 || b.CPU.CPUs != 8 || b.CPU.Limit != 1.5 || len(b.Holders) != 1 {
			t.Fatalf("overflow=%v: busy reply %+v", overflow, b)
		}
		if got := b.CPU.String(); got != "load 30.4 on 8 vCPUs" {
			t.Fatalf("explained as %q", got)
		}
	}
	if s, _ := cpuJob(t, root, protocol.Acquire{ReadOnly: true, MaxCPUPressure: 1.5}); s == nil {
		t.Fatal("a pull was held back for CPU")
	}
	if s, _ := cpuJob(t, root, protocol.Acquire{}); s == nil {
		t.Fatal("held back for CPU with the gate off (an older client, or max_cpu_pressure = 0)")
	}
	setLoad(12) // exactly 1.5 per vCPU: still held back
	if s, b := cpuJob(t, root, hot); s != nil || b.CPU == nil {
		t.Fatalf("admitted at the limit: %+v", b)
	}
	setLoad(11.6)
	if s, _ := cpuJob(t, root, hot); s == nil {
		t.Fatal("still held back once the load dropped below the limit")
	}
}

// A full runner says it is full, and, when its CPUs are over the job's
// limit too, that they are (so the hold outlasts a slot that frees). An
// overflow request finds room beside jobs that only prepare, and is held
// back for CPU alone there, until every token it may take is held.
func TestFullRunnerIsNotHeldForCPU(t *testing.T) {
	root := t.TempDir()
	setLoad := fakeLoad(t, 8, 2)
	a := protocol.Acquire{MaxCPUPressure: 1.5}
	for i := 0; i < 4; i++ {
		if s, _ := cpuJob(t, root, a); s == nil {
			t.Fatalf("job %d refused", i+1)
		}
	}
	if s, b := cpuJob(t, root, a); s != nil || b.CPU != nil || len(b.Holders) != 4 {
		t.Fatalf("full, cool runner answered %+v", b)
	}
	setLoad(30)
	if s, b := cpuJob(t, root, a); s != nil || b.CPU == nil || !b.CPU.Full || b.CPU.Load1 != 30 || len(b.Holders) != 4 {
		t.Fatalf("full, hot runner answered %+v", b)
	}
	over := a
	over.Overflow = true
	if s, b := cpuJob(t, root, over); s != nil || b.CPU == nil || b.CPU.Full || b.CPU.CPUs != 8 || b.CPU.Load1 != 30 || b.CPU.Limit != 1.5 {
		t.Fatalf("overflow beside preparing jobs at load 30: %+v, want held back for CPU alone", b)
	}
	setLoad(2)
	for i := 4; i < protocol.AdmitLimit(4); i++ {
		if s, _ := cpuJob(t, root, over); s == nil {
			t.Fatalf("overflow job %d refused", i+1)
		}
	}
	setLoad(30)
	if s, b := cpuJob(t, root, over); s != nil || b.CPU == nil || !b.CPU.Full {
		t.Fatalf("every token held: %+v, want full (and hot)", b)
	}
}

// A load that can't be read (not Linux) never holds a job back.
func TestUnreadableLoadHoldsNothing(t *testing.T) {
	root := t.TempDir()
	old := loadAvg
	loadAvg = func() (float64, bool) { return 100, false }
	t.Cleanup(func() { loadAvg = old })
	for i := 0; i < 2; i++ {
		if s, _ := cpuJob(t, root, protocol.Acquire{MaxCPUPressure: 0.001}); s == nil {
			t.Fatalf("job %d held back on an unreadable load", i+1)
		}
	}
}

// A job waiting for its exact workspace (or any job told to wait) waits
// for the load to drop, saying so, and times out naming the CPUs.
func TestWaitingJobTimesOutOnCPU(t *testing.T) {
	root := t.TempDir()
	fakeLoad(t, 8, 30.4)
	if s, _ := cpuJob(t, root, protocol.Acquire{MaxCPUPressure: 1.5}); s == nil {
		t.Fatal("first job refused")
	}
	s := testSession(t, root)
	out := &syncBuf{}
	s.c = protocol.NewConn(strings.NewReader(""), out)
	err := s.acquire(protocol.Acquire{RepoID: "r", MaxSlots: 4, MaxCPUPressure: 1.5, Wait: true, QueueMS: 300})
	if protoCode(err) != protocol.CodeQueueTimeout || !strings.Contains(err.Error(), "the runner's CPUs were over max_cpu_pressure (load 30.4 on 8 vCPUs)") {
		t.Fatalf("wait ended with %v", err)
	}
	in := protocol.NewConn(bytes.NewReader(sent(out)), nil)
	var w protocol.Waiting
	for {
		f, err := in.ReadFrame()
		if err != nil {
			break
		}
		if env, err := protocol.Decode(f); err == nil && env.Type == protocol.TypeWaiting {
			_ = env.Unmarshal(&w)
		}
	}
	if w.CPU == nil || w.CPU.Load1 != 30.4 || w.CPU.CPUs != 8 || w.CPU.Limit != 1.5 {
		t.Fatalf("waiting notice %+v", w)
	}
}

// waitForRun has s take its run permit in the background; the func
// returned waits for it. A wait the test never joined is canceled and
// joined at cleanup.
func waitForRun(t *testing.T, s *Session) func() error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := s.takeRun()
		done <- err
	}()
	joined := false
	t.Cleanup(func() {
		if !joined {
			s.frames <- cancelFrame(t)
			<-done
		}
	})
	return func() error {
		t.Helper()
		select {
		case err := <-done:
			joined = true
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("the job never got its run permit")
			return nil
		}
	}
}

// #353: a prepared job with a run permit free waits while the CPUs are
// over its limit beside a running command, saying why once, and starts
// once the load drops; the first command to run never waits for CPU.
func TestRunPermitWaitsForCPUAndRecovers(t *testing.T) {
	root := t.TempDir()
	setLoad := fakeLoad(t, 8, 30.4)
	a, _ := cpuJob(t, root, protocol.Acquire{MaxCPUPressure: 1.5})
	setLoad(2)
	b, _ := cpuJob(t, root, protocol.Acquire{MaxCPUPressure: 1.5})
	if a == nil || b == nil {
		t.Fatal("jobs refused")
	}
	setLoad(30.4)
	if _, err := a.takeRun(); err != nil {
		t.Fatal(err) // alone: never held back for CPU
	}
	out := &syncBuf{}
	b.c = protocol.NewConn(strings.NewReader(""), out)
	wait := waitForRun(t, b)
	eventually(t, "the job to wait for CPU", func() bool {
		ev, _ := sentEvents(out, "")
		return strings.HasPrefix(ev["run_wait"], "waiting for CPU: load 30.4 on 8 vCPUs")
	})
	if h := holderOf(t, root, b.tokenIdx); h.Phase != protocol.PhaseRunWait {
		t.Fatalf("waiting holder %+v", h)
	}
	setLoad(4)
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	if h := holderOf(t, root, b.tokenIdx); h.Phase != protocol.PhaseRun || b.runIdx == a.runIdx {
		t.Fatalf("holder once the load dropped %+v (a holds permit %d)", h, a.runIdx)
	}
	if ev, _ := sentEvents(out, ""); !strings.HasSuffix(ev["run_slot"], "for CPU") {
		t.Fatalf("run_slot %q", ev["run_slot"])
	}
}

// The gate lifts for a waiting job once the last running command ends,
// however high the load still is: nothing waiting would lower it.
func TestLastCommandEndingLiftsCPUWait(t *testing.T) {
	root := t.TempDir()
	setLoad := fakeLoad(t, 8, 2)
	a, _ := cpuJob(t, root, protocol.Acquire{MaxCPUPressure: 1.5})
	b, _ := cpuJob(t, root, protocol.Acquire{MaxCPUPressure: 1.5})
	if _, err := a.takeRun(); err != nil {
		t.Fatal(err)
	}
	setLoad(40)
	wait := waitForRun(t, b)
	eventually(t, "the job to wait", func() bool { return holderOf(t, root, b.tokenIdx).Phase == protocol.PhaseRunWait })
	a.releaseRun()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	if h := holderOf(t, root, b.tokenIdx); h.Phase != protocol.PhaseRun {
		t.Fatalf("holder %+v", h)
	}
}
