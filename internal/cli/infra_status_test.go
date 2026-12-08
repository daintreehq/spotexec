package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/daintreehq/spotexec/internal/client"
	"github.com/daintreehq/spotexec/internal/config"
	"github.com/daintreehq/spotexec/internal/helper"
	"github.com/daintreehq/spotexec/internal/protocol"
	"github.com/daintreehq/spotexec/internal/provider"
)

// A fleet VM that no longer matches the runner's config is marked in
// `spotexec status`, with why.
func TestStatusMarksMismatchedVM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	printStatus(f, []runnerStatus{
		{Name: "spot/i-old", Type: "aws-spot", Fleet: "spot", Mismatch: "c6a.2xlarge doesn't have 8 vCPUs, at least 32 GiB",
			Info: provider.Info{State: provider.StateRunning, InstanceID: "i-old", InstanceType: "c6a.2xlarge"}},
		{Name: "spot/i-new", Type: "aws-spot", Fleet: "spot",
			Info: provider.Info{State: provider.StateRunning, InstanceID: "i-new", InstanceType: "r6a.2xlarge"}},
	}, nil)
	f.Close()
	b, _ := os.ReadFile(path)
	out := string(b)
	lines := strings.Split(out, "\n")
	if !strings.Contains(lines[1], "outdated") || strings.Contains(lines[2], "outdated") {
		t.Fatalf("state column:\n%s", out)
	}
	if !strings.Contains(out, "spot/i-old: doesn't match the current config (c6a.2xlarge doesn't have 8 vCPUs, at least 32 GiB)") {
		t.Fatalf("no reason:\n%s", out)
	}
}

type matcherFleet struct {
	provider.Fleet
	got map[string]string
}

func (m matcherFleet) Mismatches(context.Context, []provider.Instance) map[string]string {
	return m.got
}

// Status asks a fleet that can judge its VMs, and not one that can't.
func TestFleetMismatches(t *testing.T) {
	insts := []provider.Instance{{ID: "i-old"}}
	want := map[string]string{"i-old": "c6a.2xlarge is not in instance_types"}
	if got := fleetMismatches(context.Background(), matcherFleet{got: want}, insts); got["i-old"] != want["i-old"] {
		t.Fatalf("%q", got)
	}
	var plain provider.Fleet = matcherFleet{}.Fleet
	if got := fleetMismatches(context.Background(), plain, insts); got != nil {
		t.Fatalf("%q", got)
	}
}

// The SLOTS column shows the slot count the VM's running jobs agreed on,
// not the viewer's max_slots; an idle VM, or one whose helper doesn't
// report it, falls back to the viewer's setting.
func TestStatusSlotsShowVMCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	running := provider.Info{State: provider.StateRunning}
	three := []protocol.Holder{{Token: 1}, {Token: 2}, {Token: 3}}
	printStatus(f, []runnerStatus{
		{Name: "busy", r: &config.Runner{MaxSlots: 2}, Info: running, Helper: &helper.Status{CPUs: 8, Holders: three, SlotCount: 4}},
		{Name: "idle", r: &config.Runner{MaxSlots: 3}, Info: running, Helper: &helper.Status{CPUs: 8, Holders: []protocol.Holder{}}},
		{Name: "older", r: &config.Runner{}, Info: running, Helper: &helper.Status{CPUs: 8, Holders: three[:1]}},
	}, nil)
	f.Close()
	b, _ := os.ReadFile(path)
	lines := strings.Split(string(b), "\n")
	for i, want := range []string{"3/4", "0/3", "1/2"} {
		if !strings.Contains(lines[i+1], " "+want+" ") {
			t.Fatalf("row %d: want slots %s:\n%s", i+1, want, b)
		}
	}
}

type regionListerFleet struct {
	provider.Fleet
	insts    []provider.Instance
	unlisted map[string]error
}

func (f regionListerFleet) ListReachable(context.Context) ([]provider.Instance, map[string]error, error) {
	return f.insts, f.unlisted, nil
}

// One region that can't be listed shows as its own unknown row, with why,
// beside the instances of the regions that could be.
func TestStatusShowsReachableRegions(t *testing.T) {
	t.Setenv("SPOTEXEC_STATE_DIR", t.TempDir())
	r := &config.Runner{Name: "spot", Type: config.TypeAWSSpot, Region: "us-east-2", Regions: []string{"us-east-2", "ap-south-1", "eu-north-1"}}
	f := regionListerFleet{
		insts: []provider.Instance{{ID: "i-ok", State: provider.StatePending, Region: "us-east-2"}},
		unlisted: map[string]error{"ap-south-1": errors.New("no answer within 15s"),
			"eu-north-1": errors.New("UnauthorizedOperation")},
	}
	defer func(n func(*config.Runner) (provider.Provider, error)) { newProvider = n }(newProvider)
	newProvider = func(*config.Runner) (provider.Provider, error) { return f, nil }
	rows := gatherStatus(context.Background(), []*config.Runner{r}, nil)
	var names []string
	for _, row := range rows {
		names = append(names, row.Name+"="+string(row.Info.State))
	}
	if got := strings.Join(names, " "); got != "spot/ap-south-1=unknown spot/eu-north-1=unknown spot/i-ok=pending" {
		t.Fatalf("rows %s", got)
	}
	if rows[0].Info.Region != "ap-south-1" || rows[0].Info.InstanceID != "" {
		t.Fatalf("region row %+v", rows[0])
	}
	path := filepath.Join(t.TempDir(), "out")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	printStatus(out, rows, nil)
	out.Close()
	b, _ := os.ReadFile(path)
	text := string(b)
	lines := strings.Split(text, "\n")
	if !strings.Contains(lines[1], "aws-spot ap-south-1") || !strings.Contains(lines[1], "unknown") || !strings.Contains(lines[1], "instances not listed") {
		t.Fatalf("region row:\n%s", text)
	}
	if !strings.Contains(lines[3], "spot/i-ok") {
		t.Fatalf("instance row:\n%s", text)
	}
	if !strings.Contains(text, "spot/ap-south-1: couldn't list ap-south-1: no answer within 15s") {
		t.Fatalf("no reason:\n%s", text)
	}
	// Nothing listed and regions missing: those regions, not "0 instances".
	f.insts = nil
	newProvider = func(*config.Runner) (provider.Provider, error) { return f, nil }
	rows = gatherStatus(context.Background(), []*config.Runner{r}, nil)
	names = nil
	for _, row := range rows {
		names = append(names, row.Name+"="+string(row.Info.State)+" "+row.Error)
	}
	want := "spot/ap-south-1=unknown couldn't list ap-south-1: no answer within 15s|spot/eu-north-1=unknown couldn't list eu-north-1: UnauthorizedOperation"
	if got := strings.Join(names, "|"); got != want {
		t.Fatalf("rows %s", got)
	}
}

// A fleet in one region keeps its strict listing.
func TestListFleetPlain(t *testing.T) {
	boom := errors.New("boom")
	if _, unlisted, err := listFleet(context.Background(), listOnlyFleet{err: boom}); err != boom || unlisted != nil {
		t.Fatalf("%v %v", unlisted, err)
	}
	insts, unlisted, err := listFleet(context.Background(), listOnlyFleet{insts: []provider.Instance{{ID: "i-one"}}})
	if err != nil || unlisted != nil || len(insts) != 1 || insts[0].ID != "i-one" {
		t.Fatalf("%v %v %v", insts, unlisted, err)
	}
}

type listOnlyFleet struct {
	provider.Fleet
	insts []provider.Instance
	err   error
}

func (f listOnlyFleet) List(context.Context) ([]provider.Instance, error) { return f.insts, f.err }

// Status reads a consolidating fleet's roles, but doesn't wait out a pool
// manager that holds the pool's lock through a slow listing; a fleet under
// another policy has no roles to show.
func TestFleetRoles(t *testing.T) {
	t.Setenv("SPOTEXEC_STATE_DIR", t.TempDir())
	r := &config.Runner{Name: "spot", Type: config.TypeAWSSpot} // consolidate by default
	dir := provider.RunnerStateDir(r.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sched := `{"version":1,"vms":{"i-a":{"role":"standby","reason":"surplus"}}}`
	if err := os.WriteFile(filepath.Join(dir, "sched.json"), []byte(sched), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := fleetRoles(context.Background(), r, client.NewPool(r, regionListerFleet{})); got["i-a"].Role != "standby" || got["i-a"].Reason != "surplus" {
		t.Fatalf("roles %v", got)
	}
	shadow := *r
	shadow.Scheduling.Policy = config.PolicyShadow
	if got := fleetRoles(context.Background(), &shadow, client.NewPool(&shadow, regionListerFleet{})); len(got) != 0 {
		t.Fatalf("shadow roles shown: %v", got)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "pool.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { rolesTimeout = d }(rolesTimeout)
	rolesTimeout = 100 * time.Millisecond
	start := time.Now()
	if got := fleetRoles(context.Background(), r, client.NewPool(r, regionListerFleet{})); len(got) != 0 {
		t.Fatalf("roles %v", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("waited %s for the pool lock", d)
	}
}

// The slots column counts the jobs running commands; jobs a helper
// admitted to wait for a run permit, or to prepare or write back
// meanwhile, are shown beside it, and each holder line says what its job
// is doing.
func TestStatusSlotsCountRunningJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	hs := []protocol.Holder{
		{Token: 1, Phased: true, Phase: protocol.PhaseRun, Run: 1, Client: protocol.ClientInfo{Command: "sx test a"}},
		{Token: 2, Phased: true, Client: protocol.ClientInfo{Command: "sx test b"}},
		{Token: 3, Phased: true, Phase: protocol.PhaseRunWait, Client: protocol.ClientInfo{Command: "sx test c"}},
		{Token: 4, Phased: true, Client: protocol.ClientInfo{Command: "sx test d"}},
	}
	printStatus(f, []runnerStatus{{Name: "spot/i-1", Type: "aws-spot", r: &config.Runner{MaxSlots: 2},
		Info:   provider.Info{State: provider.StateRunning, InstanceID: "i-1"},
		Helper: &helper.Status{Holders: hs, IdleS: -1}}}, nil)
	f.Close()
	b, _ := os.ReadFile(path)
	out := string(b)
	if !strings.Contains(out, " 1/2 (+1 waiting, +2 preparing) ") {
		t.Fatalf("slots column:\n%s", out)
	}
	for _, want := range []string{"slot 1: sx test a  (", "slot 2: sx test b [preparing or writing back]", "slot 3: sx test c [waiting for a free slot to run]"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

// An exclusive run holds several tokens: one job, taking the whole VM.
func TestStatusCountsExclusiveRunOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	var hs []protocol.Holder
	for i := 1; i <= 4; i++ {
		hs = append(hs, protocol.Holder{Token: i, HelperPID: 77, Client: protocol.ClientInfo{Command: "sx --exclusive build"}})
	}
	printStatus(f, []runnerStatus{{Name: "spot/i-1", Type: "aws-spot", r: &config.Runner{MaxSlots: 2},
		Info:   provider.Info{State: provider.StateRunning, InstanceID: "i-1"},
		Helper: &helper.Status{Holders: hs, IdleS: -1}}}, nil)
	f.Close()
	b, _ := os.ReadFile(path)
	if out := string(b); !strings.Contains(out, " 2/2 ") || strings.Contains(out, "(+") || strings.Contains(out, "4/2") {
		t.Fatalf("slots column:\n%s", out)
	}
}

// Jobs waiting for a run permit aren't running yet: with every permit
// taken, the slots column stays at the slot count and shows the waiting
// job beside it, apart from the jobs still preparing (#276).
func TestStatusSlotsShowPermitWaitersApart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	var hs []protocol.Holder
	for i := 1; i <= 6; i++ {
		hs = append(hs, protocol.Holder{Token: i, HelperPID: 100 + i, Phased: true, Phase: protocol.PhaseRun, Run: i})
	}
	hs = append(hs,
		protocol.Holder{Token: 7, HelperPID: 107, Phased: true, Phase: protocol.PhaseRunWait},
		protocol.Holder{Token: 8, HelperPID: 108, Phased: true, Phase: protocol.PhaseRunWait},
		protocol.Holder{Token: 9, HelperPID: 109, Phased: true})
	printStatus(f, []runnerStatus{{Name: "spot/i-1", Type: "aws-spot", r: &config.Runner{MaxSlots: 6},
		Info:   provider.Info{State: provider.StateRunning, InstanceID: "i-1"},
		Helper: &helper.Status{Holders: hs, SlotCount: 6, IdleS: -1}}}, nil)
	f.Close()
	b, _ := os.ReadFile(path)
	if out := string(b); !strings.Contains(out, " 6/6 (+2 waiting, +1 preparing) ") {
		t.Fatalf("slots column:\n%s", out)
	}
}

// jobPhases counts a run holding several tokens once, a run permit once
// (a job releasing one unlocks it before clearing its record), and each
// token without a record apart.
func TestJobPhases(t *testing.T) {
	run := func(pid, permit int) protocol.Holder {
		return protocol.Holder{HelperPID: pid, Phased: true, Phase: protocol.PhaseRun, Run: permit}
	}
	wait := protocol.Holder{HelperPID: 30, Phased: true, Phase: protocol.PhaseRunWait}
	prep := protocol.Holder{HelperPID: 40, Phased: true}
	excl := protocol.Holder{HelperPID: 50}
	for _, c := range []struct {
		name    string
		hs      []protocol.Holder
		r, w, p int
	}{
		{"exclusive", []protocol.Holder{excl, excl, excl}, 1, 0, 0},
		{"no records", []protocol.Holder{{}, {}}, 2, 0, 0},
		{"phases", []protocol.Holder{run(10, 1), wait, prep}, 1, 1, 1},
		{"permit handoff", []protocol.Holder{run(10, 1), run(11, 1), run(12, 2)}, 2, 0, 1},
		{"waiter only", []protocol.Holder{wait}, 0, 1, 0},
	} {
		r, w, p := jobPhases(c.hs)
		if r != c.r || w != c.w || p != c.p {
			t.Errorf("%s: jobPhases = %d running, %d waiting, %d preparing; want %d, %d, %d", c.name, r, w, p, c.r, c.w, c.p)
		}
	}
}

// A group with no jobs is left out of the slots column.
func TestStatusSlotsOmitEmptyGroups(t *testing.T) {
	for want, hs := range map[string][]protocol.Holder{
		" 1/1 (+1 waiting) ": {
			{Token: 1, HelperPID: 10, Phased: true, Phase: protocol.PhaseRun, Run: 1},
			{Token: 2, HelperPID: 20, Phased: true, Phase: protocol.PhaseRunWait},
		},
		" 0/1 (+1 preparing) ": {{Token: 1, HelperPID: 10, Phased: true}},
	} {
		path := filepath.Join(t.TempDir(), "out")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		printStatus(f, []runnerStatus{{Name: "spot/i-1", Type: "aws-spot", r: &config.Runner{MaxSlots: 1},
			Info:   provider.Info{State: provider.StateRunning, InstanceID: "i-1"},
			Helper: &helper.Status{Holders: hs, SlotCount: 1, IdleS: -1}}}, nil)
		f.Close()
		b, _ := os.ReadFile(path)
		if out := string(b); !strings.Contains(out, want) {
			t.Errorf("no %q in slots column:\n%s", want, out)
		}
	}
}

// #353: status marks a VM whose CPU pressure holds new runs back (it holds
// a job, and its load per vCPU is at or over the runner's
// max_cpu_pressure), with why, and not an idle one, a cool one, or one
// whose runner turns the gate off.
func TestStatusMarksCPUHeldVM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	running := provider.Info{State: provider.StateRunning}
	jobs := []protocol.Holder{{Token: 1, HelperPID: 10, Phased: true, Phase: protocol.PhaseRun, Run: 1}}
	off := 0.0
	rows := []runnerStatus{
		{Name: "hot", r: &config.Runner{MaxSlots: 4}, Info: running, Helper: &helper.Status{CPUs: 8, Load1: 30.4, Holders: jobs}},
		{Name: "idle", r: &config.Runner{MaxSlots: 4}, Info: running, Helper: &helper.Status{CPUs: 8, Load1: 30.4, Holders: []protocol.Holder{}}},
		{Name: "cool", r: &config.Runner{MaxSlots: 4}, Info: running, Helper: &helper.Status{CPUs: 8, Load1: 11.6, Holders: jobs}},
		{Name: "off", r: &config.Runner{MaxSlots: 4, MaxCPUPressure: &off}, Info: running, Helper: &helper.Status{CPUs: 8, Load1: 30.4, Holders: jobs}},
	}
	printStatus(f, rows, nil)
	f.Close()
	b, _ := os.ReadFile(path)
	out := string(b)
	lines := strings.Split(out, "\n")
	for i, want := range []bool{true, false, false, false} {
		if got := strings.Contains(lines[i+1], " held "); got != want {
			t.Errorf("row %q: held %v, want %v:\n%s", rows[i].Name, got, want, out)
		}
	}
	if !strings.Contains(out, "  hot: held back for CPU: load 30.4 on 8 vCPUs is at or over max_cpu_pressure (1.5 per vCPU): it takes no new runs, nor starts another command, until its load drops below 12.0") {
		t.Fatalf("no reason:\n%s", out)
	}
	if strings.Count(out, "held back for CPU") != 1 {
		t.Fatalf("more than one VM explained as held back:\n%s", out)
	}
	var js bytes.Buffer
	if err := writeStatusJSON(&js, rows); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Runners []struct {
			Name    string            `json:"name"`
			CPUHeld *protocol.CPULoad `json:"cpu_held"`
		} `json:"runners"`
	}
	if err := json.Unmarshal(js.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Runners) != len(rows) {
		t.Fatalf("%d rows in JSON, want %d", len(doc.Runners), len(rows))
	}
	for i, r := range doc.Runners {
		if r.Name != rows[i].Name {
			t.Fatalf("JSON row %d is %q, want %q", i, r.Name, rows[i].Name)
		}
		if c := r.CPUHeld; (c != nil) != (i == 0) || (c != nil && (c.Load1 != 30.4 || c.CPUs != 8 || c.Limit != 1.5)) {
			t.Fatalf("%s: cpu_held %+v", r.Name, c)
		}
	}
	// Holders without a record (a status probe testing tokens) hold no
	// job, and an exclusive run keeps new runs out whatever the load.
	probes := &helper.Status{CPUs: 8, Load1: 30.4, Holders: []protocol.Holder{{Token: 1}}}
	exclusive := &helper.Status{CPUs: 8, Load1: 30.4, Holders: []protocol.Holder{{Token: 1, HelperPID: 7}, {Token: 2, HelperPID: 7}}}
	for _, h := range []*helper.Status{probes, exclusive} {
		if c := cpuHeldBack(&config.Runner{}, h); c != nil {
			t.Fatalf("holders %+v: held back for CPU", h.Holders)
		}
	}
}
