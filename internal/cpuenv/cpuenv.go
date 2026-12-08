// Package cpuenv holds the worker-count variables that `cpu_env = true`
// sets for a job sharing its machine, so tools that size their pools from
// the CPU count size them from the job's share instead.
//
// Only variables that cap a default sized from the CPU count are set:
// MAKEFLAGS=-j and CMAKE_BUILD_PARALLEL_LEVEL would turn on parallelism a
// build doesn't use by default, UV_THREADPOOL_SIZE defaults to 4 whatever
// the CPUs, and Jest, Playwright and Node's os.availableParallelism() read
// no variable at all.
package cpuenv

import "strconv"

// group is variables set together: max to the share, and min, if any, to
// 1. A group is left alone when any of its variables is already set.
type group struct{ max, min string }

var groups = []group{
	{max: "OMP_NUM_THREADS"},               // OpenMP and OpenBLAS threads, and what GNU nproc prints
	{max: "GOMAXPROCS"},                    // Go's scheduler threads
	{max: "CARGO_BUILD_JOBS"},              // parallel rustc jobs
	{max: "PYTEST_XDIST_AUTO_NUM_WORKERS"}, // pytest-xdist's `-n auto`
	{max: "VITEST_MAX_WORKERS"},            // Vitest 4
	// Vitest 1-3, per pool. Vitest 1 and 2 default the minimum to the
	// CPUs less one, and refuse a maximum below it.
	{max: "VITEST_MAX_THREADS", min: "VITEST_MIN_THREADS"},
	{max: "VITEST_MAX_FORKS", min: "VITEST_MIN_FORKS"},
}

// Vars lists every variable Fill may set, in the order the docs list them.
var Vars = func() []string {
	var v []string
	for _, g := range groups {
		v = append(v, g.max)
		if g.min != "" {
			v = append(v, g.min)
		}
	}
	return v
}()

// Shared reports whether a job whose share is share of a machine's cpus
// CPUs shares it, so it gets the variables: a job that may use every CPU
// (--exclusive, one slot, a one-CPU machine) leaves tools to see them all.
func Shared(share, cpus int) bool { return share >= 1 && share < cpus }

// Fill sets the variables in env when the job shares its machine, leaving
// alone each group with a variable the caller already set (to anything,
// empty included). set reports whether a variable is set already; nil
// means only what env holds.
func Fill(env map[string]string, share, cpus int, set func(string) bool) {
	if !Shared(share, cpus) {
		return
	}
	isSet := func(k string) bool {
		if k == "" {
			return false
		}
		_, ok := env[k]
		return ok || (set != nil && set(k))
	}
	for _, g := range groups {
		if isSet(g.max) || isSet(g.min) {
			continue
		}
		env[g.max] = strconv.Itoa(share)
		if g.min != "" {
			env[g.min] = "1"
		}
	}
}
