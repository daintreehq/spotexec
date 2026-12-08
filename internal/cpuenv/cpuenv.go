// Package cpuenv holds the worker-count variables that `cpu_env = true`
// sets for a job sharing its machine, so tools that size their pools from
// the CPU count size them from the job's share instead.
//
// Only variables that cap a default sized from the CPU count are set:
// MAKEFLAGS=-j and CMAKE_BUILD_PARALLEL_LEVEL would turn on parallelism a
// build doesn't use by default, UV_THREADPOOL_SIZE defaults to 4 whatever
// the CPUs, and Jest, Playwright and Node's os.availableParallelism() read
// no variable at all. Vitest 1-3's VITEST_MAX_THREADS and VITEST_MAX_FORKS
// are left out too: Vitest 1 and 2 default the minimum to the CPUs less
// one and refuse a smaller maximum, so a maximum set here would need a
// minimum beside it, and any minimum the project or a command sets on its
// own would then fail the run.
package cpuenv

import "strconv"

// Vars are the variables set to the job's share, in the order the docs
// list them.
var Vars = []string{
	"OMP_NUM_THREADS",               // OpenMP threads, and what GNU nproc prints
	"GOMAXPROCS",                    // Go's scheduler threads
	"CARGO_BUILD_JOBS",              // parallel rustc jobs
	"PYTEST_XDIST_AUTO_NUM_WORKERS", // pytest-xdist's `-n auto`
	"VITEST_MAX_WORKERS",            // Vitest 4
}

// Shared reports whether a job whose share is share of a machine's cpus
// CPUs shares it, so it gets the variables: a job that may use every CPU
// (--exclusive, one slot, a one-CPU machine) leaves tools to see them all.
func Shared(share, cpus int) bool { return share >= 1 && share < cpus }

// Fill sets each of Vars to share in env when the job shares its machine,
// leaving alone any the caller already set (to anything, empty included).
// set reports whether a variable is set already; nil means only what env
// holds.
func Fill(env map[string]string, share, cpus int, set func(string) bool) {
	if !Shared(share, cpus) {
		return
	}
	v := strconv.Itoa(share)
	for _, k := range Vars {
		if _, ok := env[k]; ok || (set != nil && set(k)) {
			continue
		}
		env[k] = v
	}
}
