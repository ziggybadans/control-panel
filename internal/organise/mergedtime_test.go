package organise

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mergerfs with func.getattr=newest compares whole seconds, lets a later
// branch win a tie, and shows that branch's full timestamp.
func TestMergedMtimeFollowsMergerfsNewest(t *testing.T) {
	const s = int64(1_762_677_554) * 1e9 // some whole second
	cases := []struct {
		name  string
		times []int64 // one copy per branch, in branch order
		want  int64
	}{
		{"one copy", []int64{s + 5}, s + 5},
		{"tie: the later branch wins, not the most nanoseconds",
			[]int64{s + 900_000_000, s + 950_000_000, s + 373_958_776}, s + 373_958_776},
		{"tie on the first two: the later of them",
			[]int64{s + 2e9 + 10, s + 2e9 + 999_999_999, s + 7}, s + 2e9 + 999_999_999},
		{"tie: the later branch wins even with fewer nanoseconds",
			[]int64{s + 999_999_999, s + 1}, s + 1},
		{"no tie: the newest second wins, wherever it is",
			[]int64{s + 999_999_999, s + 1e9 + 1, s + 500_000_000}, s + 1e9 + 1},
		{"no tie: a later branch with an older second doesn't win",
			[]int64{s + 3e9, s + 2e9 + 999_999_999}, s + 3e9},
		{"before 1970 the second rounds down", []int64{-1, -1e9 + 5}, -1e9 + 5},
	}
	for _, c := range cases {
		nodes := make([]node, len(c.times))
		for i, ns := range c.times {
			nodes[i].MtimeNs = ns
		}
		if got := mergedMtime(nodes); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

// A folder spread over drives is checked against the time mergerfs shows,
// which is what the planner recorded: on a tie in the second that is the
// later drive's copy, even when another copy has more nanoseconds.
func TestFolderTimeIsComparedAsMergerfsShowsIt(t *testing.T) {
	base := time.Date(2025, 11, 9, 8, 39, 14, 0, time.UTC)
	for _, c := range []struct {
		name   string
		nanos  []time.Duration // folder time on each drive, after base
		shown  time.Duration   // what mergerfs shows
		others []time.Duration // values from other copies, which must refuse
	}{
		{"tie", []time.Duration{900_000_000, 950_000_000, 373_958_776}, 373_958_776,
			[]time.Duration{950_000_000, 900_000_000}},
		{"no tie", []time.Duration{900_000_000, time.Second + 1_000, 950_000_000}, time.Second + 1_000,
			[]time.Duration{950_000_000, 900_000_000}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPool(t, len(c.nanos))
			dir := "users/ziggy/Backups/Set"
			for d := range c.nanos {
				p.write(d, dir+"/f"+string(rune('0'+d)), "x")
			}
			for d, ns := range c.nanos {
				at := base.Add(ns)
				if err := os.Chtimes(filepath.Join(p.rc.Branches[d], filepath.FromSlash(dir)), at, at); err != nil {
					t.Fatal(err)
				}
			}
			exp := p.expect(dir)
			if want := base.Add(c.shown).UnixNano(); *exp.MtimeNs != want {
				t.Fatalf("expect gave %d, want mergerfs's %d", *exp.MtimeNs, want)
			}
			eng := p.engine()
			check := func(mt int64) error {
				e := exp
				e.MtimeNs = &mt
				op := &Op{ID: "set", Kind: KindMove, From: dir, To: "users/ziggy/Backups/Set A", Expect: e}
				_, err := eng.plan(context.Background(), op, false, nil)
				return err
			}
			if err := check(base.Add(c.shown).UnixNano()); err != nil {
				t.Fatalf("the time mergerfs shows was refused: %v", err)
			}
			for _, o := range c.others {
				err := check(base.Add(o).UnixNano())
				if err == nil || !strings.Contains(err.Error(), "changed since") {
					t.Errorf("another copy's time (+%v) gave %v, want a refusal", o, err)
				}
			}
		})
	}
}
