package cpuenv

import (
	"strconv"
	"strings"
	"testing"
)

// want is what Fill sets k to for a share: a Vitest minimum is 1.
func want(k string, share int) string {
	if strings.HasPrefix(k, "VITEST_MIN_") {
		return "1"
	}
	return strconv.Itoa(share)
}

func TestFill(t *testing.T) {
	for _, c := range []struct {
		name        string
		share, cpus int
		shared      bool
	}{
		{"shared", 2, 8, true},
		{"uneven share", 1, 3, true},
		{"exclusive", 8, 8, false},
		{"one CPU, several slots", 1, 1, false},
		{"no share", 0, 8, false},
	} {
		env := map[string]string{}
		Fill(env, c.share, c.cpus, nil)
		if Shared(c.share, c.cpus) != c.shared {
			t.Errorf("%s: Shared = %v", c.name, !c.shared)
		}
		if !c.shared {
			if len(env) != 0 {
				t.Errorf("%s: set %v", c.name, env)
			}
			continue
		}
		if len(env) != len(Vars) {
			t.Errorf("%s: set %v, want all of %v", c.name, env, Vars)
		}
		for _, k := range Vars {
			if env[k] != want(k, c.share) {
				t.Errorf("%s: %s = %q, want %s", c.name, k, env[k], want(k, c.share))
			}
		}
	}
}

func TestFillKeepsWhatIsSet(t *testing.T) {
	// Already in env, even empty, or set elsewhere: left alone. So is the
	// rest of a Vitest pair, so a minimum the project chose is never
	// above the maximum set here.
	env := map[string]string{"GOMAXPROCS": "6", "OMP_NUM_THREADS": ""}
	Fill(env, 2, 8, func(k string) bool { return k == "VITEST_MAX_WORKERS" || k == "VITEST_MIN_FORKS" })
	exp := map[string]string{"GOMAXPROCS": "6", "OMP_NUM_THREADS": "", "CARGO_BUILD_JOBS": "2",
		"PYTEST_XDIST_AUTO_NUM_WORKERS": "2", "VITEST_MAX_THREADS": "2", "VITEST_MIN_THREADS": "1"}
	if len(env) != len(exp) {
		t.Fatalf("env %v, want %v", env, exp)
	}
	for k, v := range exp {
		if got, ok := env[k]; !ok || got != v {
			t.Errorf("%s = %q (set %v), want %q", k, got, ok, v)
		}
	}
}
