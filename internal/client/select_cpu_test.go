package client

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/daintreehq/spotexec/internal/config"
	"github.com/daintreehq/spotexec/internal/protocol"
	"github.com/daintreehq/spotexec/internal/provider"
)

var hotCPU = &protocol.CPULoad{Load1: 30.4, CPUs: 8, Limit: config.DefaultMaxCPUPressure}

// jobHolders is n jobs' holder records, one token each.
func jobHolders(n int) []protocol.Holder {
	var hs []protocol.Holder
	for i := 1; i <= n; i++ {
		hs = append(hs, protocol.Holder{Token: i, HelperPID: 100 + i, Phased: true, Phase: protocol.PhaseRun, Run: i})
	}
	return hs
}

// hotBusy is a busy reply holding a job back for CPU on a VM with n jobs.
func hotBusy(n int) protocol.Busy { return protocol.Busy{Holders: jobHolders(n), CPU: hotCPU} }

// cpuHelpers scripts the helpers' answers to acquires, recording each
// request by host.
func cpuHelpers(t *testing.T, answer func(host string, a protocol.Acquire) (*Lease, protocol.Busy)) func(host string) []protocol.Acquire {
	t.Helper()
	var mu sync.Mutex
	asked := map[string][]protocol.Acquire{}
	old := tryAcquireFn
	tryAcquireFn = func(_ context.Context, req AcquireRequest, r *config.Runner, _ provider.Provider, tg provider.Target, _ bool) (*Lease, protocol.Busy, error) {
		if req.onSend != nil {
			if err := req.onSend(); err != nil {
				return nil, protocol.Busy{}, err
			}
		}
		a := acquireMsg(req, r, false) // what tryAcquire sends
		mu.Lock()
		asked[tg.Host] = append(asked[tg.Host], a)
		mu.Unlock()
		l, b := answer(tg.Host, a)
		if l != nil {
			l.Runner = r
		}
		return l, b, nil
	}
	t.Cleanup(func() { tryAcquireFn = old })
	return func(host string) []protocol.Acquire {
		mu.Lock()
		defer mu.Unlock()
		return append([]protocol.Acquire(nil), asked[host]...)
	}
}

// #353: a VM that had room but held the job back for CPU is skipped: the
// job goes to a VM with headroom, and the hot VM isn't asked again for
// overflow (it would refuse that too), even though its jobs only prepare.
func TestCPUHeldVMIsSkipped(t *testing.T) {
	pool := fleetsOf(t, map[string][]string{"healthy": {"b1", "b2"}})
	asked := cpuHelpers(t, func(host string, a protocol.Acquire) (*Lease, protocol.Busy) {
		switch {
		case host == "b1":
			return nil, protocol.Busy{Holders: preparingVM, CPU: hotCPU}
		case a.Overflow:
			return &Lease{Acq: overflowed}, protocol.Busy{}
		}
		return nil, protocol.Busy{Holders: preparingVM}
	})
	l, err := Acquire(context.Background(), AcquireRequest{Pool: pool, QueueTimeout: time.Minute, Rep: nopRep{}})
	WaitLaunches(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if l.InstanceID != "i-b2" {
		t.Fatalf("placed on %s, want i-b2 (b1's CPUs are oversubscribed)", l.InstanceID)
	}
	b1 := asked("b1")
	if len(b1) != 1 || b1[0].Overflow {
		t.Fatalf("b1 asked %+v, want one plain request", b1)
	}
	if b1[0].MaxCPUPressure != config.DefaultMaxCPUPressure {
		t.Fatalf("sent max_cpu_pressure %g, want the default %g", b1[0].MaxCPUPressure, config.DefaultMaxCPUPressure)
	}
}

// With no VM left that has headroom, a job held back for CPU counts as
// demand: the fleet scales out, and the queue line says why it waits.
func TestCPUHeldVMScalesOut(t *testing.T) {
	pool, fleets := fakeFleetsOf(t, map[string][]string{"healthy": {"b1"}}, 2)
	asked := cpuHelpers(t, func(host string, a protocol.Acquire) (*Lease, protocol.Busy) {
		if host == "b1" {
			return nil, protocol.Busy{Holders: preparingVM, CPU: hotCPU}
		}
		return &Lease{Acq: protocol.Acquired{Token: 1, MaxSlots: 2}}, protocol.Busy{}
	})
	rep := &recRep{}
	l, err := Acquire(context.Background(), AcquireRequest{Pool: pool, QueueTimeout: time.Minute, Rep: rep})
	WaitLaunches(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if l.InstanceID == "i-b1" || fleets["healthy"].n != 1 {
		t.Fatalf("placed on %s after %d launch(es), want one new VM", l.InstanceID, fleets["healthy"].n)
	}
	if ev := rep.event("queued"); ev == nil || ev["cpu"] != "waiting for CPU: i-b1 load 30.4 on 8 vCPUs" {
		t.Fatalf("queued event %v", ev)
	}
	for _, a := range asked("b1") {
		if a.Overflow {
			t.Fatal("b1, held back for CPU, was asked for overflow")
		}
	}
}

// The acquire sent carries the runner's max_cpu_pressure: the default when
// unset, 0 when the runner turns the gate off.
func TestAcquireCarriesCPULimit(t *testing.T) {
	if a := acquireMsg(AcquireRequest{}, &config.Runner{MaxSlots: 4}, false); a.MaxCPUPressure != 1.5 || a.MaxSlots != 4 {
		t.Fatalf("default: %+v", a)
	}
	off := 0.0
	if a := acquireMsg(AcquireRequest{}, &config.Runner{MaxCPUPressure: &off}, false); a.MaxCPUPressure != 0 {
		t.Fatalf("off: %+v", a)
	}
}

// Slots predicted to free on a VM held back for CPU don't hold a launch
// back: a freed slot there takes no job while the load stays up. The
// release that empties it does (the VM then takes a job whatever its
// load). A caller whose own max_cpu_pressure the load doesn't reach still
// waits for every release.
func TestCPUHeldVMHoldsNoLaunch(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		waited time.Duration
		ends   []time.Time
	}{
		{"a release that leaves a job", time.Second, []time.Time{now.Add(10 * time.Second), now.Add(leadDefault + time.Minute)}},
		{"brief wait", 8 * time.Second, []time.Time{{}, {}}},
	} {
		p := fullFleet(t, 1, c.waited, c.ends...)
		if d, _ := p.Plan(ctx, 0); !d.Held {
			t.Fatalf("%s: %+v, want held before the CPU hold is seen", c.name, d)
		}
		p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, hotBusy(2))
		if d, err := p.Plan(ctx, 0); err != nil || !d.Launch || d.Held {
			t.Fatalf("%s: %+v %v, want a launch", c.name, d, err)
		}
	}
	// Every job there ends within the lead: the last release empties it,
	// and it takes one job then.
	p := fullFleet(t, 1, time.Second, now.Add(10*time.Second), now.Add(20*time.Second))
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, hotBusy(2))
	if d, _ := p.Plan(ctx, 0); !d.Held || d.FreeIn <= 10*time.Second || d.FreeIn > 20*time.Second {
		t.Fatalf("the VM empties in 20s: %+v, want held until it does", d)
	}
	p = fullFleet(t, 2, time.Second, now.Add(10*time.Second), now.Add(20*time.Second))
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, hotBusy(2))
	if d, _ := p.Plan(ctx, 0); !d.Launch {
		t.Fatalf("two waiting on a VM that empties: %+v, want a launch (it takes one job while hot)", d)
	}
	// Another machine's job there (its helper counted three) may outlast
	// this machine's: the VM can't be seen to empty.
	p = fullFleet(t, 1, time.Second, now.Add(10*time.Second), now.Add(20*time.Second))
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, hotBusy(3))
	if d, _ := p.Plan(ctx, 0); !d.Launch || d.Held {
		t.Fatalf("another machine's job on the hot VM: %+v, want a launch", d)
	}
	// A VM that is full as well as hot renews the sample: a release that
	// leaves a job there still holds nothing back.
	p = fullFleet(t, 1, time.Second, now.Add(10*time.Second), now.Add(leadDefault+time.Minute))
	full := *hotCPU
	full.Full = true
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, protocol.Busy{Holders: jobHolders(2), CPU: &full})
	if d, _ := p.Plan(ctx, 0); !d.Launch || d.Held {
		t.Fatalf("full and hot: %+v, want a launch", d)
	}
	// A sample no probe has renewed for cpuHeldFor no longer counts.
	p = fullFleet(t, 1, time.Second, now.Add(10*time.Second), now.Add(leadDefault+time.Minute))
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, hotBusy(2))
	p.loaded(t, func(st *poolState) { st.Notes["i-0"].CPUAt = time.Now().Add(-cpuHeldFor - time.Second) })
	if d, _ := p.Plan(ctx, 0); !d.Held {
		t.Fatalf("an old CPU sample: %+v, want held", d)
	}
	p = fullFleet(t, 1, time.Second, now.Add(10*time.Second), now.Add(leadDefault+time.Minute))
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, hotBusy(2))
	loose := 5.0
	p.R.MaxCPUPressure = &loose
	if d, _ := p.Plan(ctx, 0); !d.Held {
		t.Fatalf("a CPU hold below the caller's own limit: %+v, want held", d)
	}
}

// A CPU hold's busy hint hides the VM only from jobs it holds back: a
// project that turns max_cpu_pressure off (or sets it higher) still finds
// it, while a full VM's hint hides it from every job.
func TestCPUHintHidesVMOnlyFromHeldJobs(t *testing.T) {
	ctx := context.Background()
	p, _ := schedPool(t, 1, 4)
	p.loaded(t, func(st *poolState) { allReady(st, time.Now()) })
	off := 0.0
	visible := func(limit *float64) (cands, ranked int) {
		t.Helper()
		p.R.MaxCPUPressure = limit
		ins, _, err := p.Candidates(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		rs, _, _, err := p.Rank(ctx, nil, claim{})
		if err != nil {
			t.Fatal(err)
		}
		return len(ins), len(rs)
	}
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, hotBusy(2))
	if c, r := visible(nil); c != 0 || r != 0 {
		t.Fatalf("held back at the default limit, yet offered: candidates %d, ranked %d", c, r)
	}
	if c, r := visible(&off); c != 1 || r != 1 {
		t.Fatalf("gate off: candidates %d, ranked %d, want the VM", c, r)
	}
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, protocol.Busy{}) // full
	if c, r := visible(&off); c != 0 || r != 0 {
		t.Fatalf("a full VM offered with the gate off: candidates %d, ranked %d", c, r)
	}
	// A full VM that is hot too hides from every job.
	full := *hotCPU
	full.Full = true
	p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, protocol.Busy{Holders: jobHolders(2), CPU: &full})
	if c, r := visible(&off); c != 0 || r != 0 {
		t.Fatalf("a full, hot VM offered with the gate off: candidates %d, ranked %d", c, r)
	}
	// A connection or boot cooldown after a CPU hold hides the VM from
	// every job.
	for _, o := range []Outcome{outRefused, OutBooting} {
		p.observeBusy(ctx, "i-0", OutBusy, time.Time{}, hotBusy(2))
		p.observeBusy(ctx, "i-0", o, time.Now(), protocol.Busy{})
		if c, r := visible(&off); c != 0 || r != 0 {
			t.Fatalf("outcome %v: a cooldown after a CPU hold ignored with the gate off: candidates %d, ranked %d", o, c, r)
		}
	}
	p.observeBusy(ctx, "i-0", OutAcquired, time.Time{}, protocol.Busy{})
	p.loaded(t, func(st *poolState) {
		if n := st.Notes["i-0"]; n.cpuHeld(&config.Runner{}, time.Now()) {
			t.Fatal("still held back for CPU after it took a job")
		}
	})
}
