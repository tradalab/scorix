package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeJobs struct {
	ok     bool
	err    error
	window time.Duration
}

func (f *fakeJobs) ClaimJob(_ context.Context, _ string, _ time.Time, every time.Duration) (bool, error) {
	f.window = every
	return f.ok, f.err
}

func TestABackgroundJobRunsOnlyOnTheReplicaThatClaimsIt(t *testing.T) {
	for name, c := range map[string]struct {
		jobs *fakeJobs
		runs int
	}{
		"claimed here":       {&fakeJobs{ok: true}, 1},
		"claimed elsewhere":  {&fakeJobs{}, 0},
		"store unreachable":  {&fakeJobs{err: errors.New("down")}, 0},
		"no store, one host": {nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			a := &appAuth{}
			w := &webAuth{}
			if c.jobs != nil {
				w.jobs = c.jobs
			}
			withWeb(a, w)
			runs := 0
			a.runOnOneReplica(context.Background(), "sweep", 24*time.Hour, func() { runs++ })
			if runs != c.runs {
				t.Fatalf("ran %d times, want %d", runs, c.runs)
			}
			if c.jobs != nil && (c.jobs.window >= 24*time.Hour || c.jobs.window < 20*time.Hour) {
				t.Fatalf("claimed over %v; a ticker firing a little early must still find the last run old enough", c.jobs.window)
			}
		})
	}
}

func withWeb(a *appAuth, w *webAuth) {
	a.once.Do(func() { a.w = w })
}
