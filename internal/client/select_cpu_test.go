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
		a := req.Base
		a.MaxSlots, a.MaxCPUPressure = r.MaxSlots, r.CPUPressureLimit() // as tryAcquire sends them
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
	cpuHelpers(t, func(host string, a protocol.Acquire) (*Lease, protocol.Busy) {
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
}
