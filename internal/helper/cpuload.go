package helper

import (
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/daintreehq/spotexec/internal/protocol"
)

// CPU pressure at admission and at the run permit (#353). Slots and the
// memory pool can both say "room" while the CPUs don't: a job's
// SPOTEXEC_CPUS is a hint its test runner may ignore, and a few runners
// each using every core put a VM's load at several times its vCPUs, which
// makes every job on it that much slower. So a runner whose 1-minute load
// per vCPU is at or above the job's limit (Acquire.MaxCPUPressure, the
// runner config's max_cpu_pressure) takes no new job beside the ones it
// holds (Busy, with CPU, so the client places it elsewhere or scales out),
// and starts no further command beside the ones running (a run_wait for
// CPU, so the client may move the job). A runner with no job, or a job
// with no other command running, is never held back: nothing waiting would
// lower the load (it comes from elsewhere), and the load average lags, so
// it would hold back the first command long after its cause ended.
//
// The 1-minute load average is read fresh for every decision: it already
// smooths the signal, and nothing has to sample it in the background. It
// lags a burst, so commands that all start within seconds each see the
// load before any of them; the slot count bounds that burst, and the gate
// holds back what comes after it.

var (
	// loadAvg reads the 1-minute load average: false where there is none
	// (not Linux) or it can't be read.
	loadAvg = readLoadAvg
	// hostCPUs is the machine's vCPU count, as status reports it.
	hostCPUs = runtime.NumCPU
)

func readLoadAvg() (float64, bool) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return v, err == nil && v >= 0
}

// cpuOver reads the runner's CPU pressure against limit (load per vCPU)
// and reports it, and whether it is at or above it. Off (limit 0) or a
// reading it can't take is never over: a run never waits for a gate that
// can't be read.
func cpuOver(limit float64) (protocol.CPULoad, bool) {
	if !(limit > 0) {
		return protocol.CPULoad{}, false
	}
	load, ok := loadAvg()
	if !ok {
		return protocol.CPULoad{}, false
	}
	c := protocol.CPULoad{Load1: load, CPUs: hostCPUs(), Limit: limit}
	return c, protocol.CPUOver(c.Load1, c.CPUs, c.Limit)
}

// admitCPU says whether a job asking for a slot is held back for CPU, and
// the load that holds it: never a pull (nothing runs), an exclusive run
// (it waits for an empty runner), or a runner holding no job (hs are the
// recorded holders).
func admitCPU(a protocol.Acquire, hs []protocol.Holder) (*protocol.CPULoad, bool) {
	if a.ReadOnly || a.Exclusive || len(hs) == 0 {
		return nil, false
	}
	c, over := cpuOver(a.MaxCPUPressure)
	if !over {
		return nil, false
	}
	return &c, true
}

// cpuWait says why this session's command can't start yet for CPU, or ""
// when it can: called under the run gate, with permit (the one it would
// take) free. A command with no other command running (no other permit
// held, nor a job of an older helper holding its slot for its whole lease)
// always starts.
func (s *Session) cpuWait(permit int) string {
	limit := s.acq.MaxCPUPressure
	if !(limit > 0) {
		return ""
	}
	active := false
	for j := 1; j <= s.maxSlots && !active; j++ {
		active = j != permit && isHeld(s.layout.RunLock(j))
	}
	for _, h := range readHolders(s.layout) {
		active = active || (!h.Phased && h.HelperPID != 0)
	}
	if !active {
		return ""
	}
	c, over := cpuOver(limit)
	if !over {
		return ""
	}
	return "waiting for CPU: " + c.String() + " (max_cpu_pressure " + strconv.FormatFloat(limit, 'g', -1, 64) + " per vCPU)"
}
