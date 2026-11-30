package organise

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression tests from an independent data-safety review. Each was a
// failing scenario against the first version of the engine.

func runAll(t *testing.T, s *Service, plan string) {
	t.Helper()
	out, _ := collect()
	_ = s.Run(context.Background(), plan, Selection{All: true}, "test", out)
}

func importErr(t *testing.T, s *Service, plan *Plan) error {
	t.Helper()
	data, _ := json.Marshal(plan)
	_, _, err := s.Import(data, "test")
	return err
}

// A keeper inside the duplicates folder (left there by an earlier plan)
// doesn't count as a copy that stays.
func TestSafetyKeeperInsideDuplicatesRejected(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/Videos/x.mp4", "same")
	p.write(0, "users/ziggy/_duplicates/Mixed/x.mp4", "same")
	s := p.service(t.TempDir())
	err := importErr(t, s, basePlan(Op{
		ID: "g", Kind: KindGather, From: "users/ziggy/Videos/x.mp4", To: "users/ziggy/_duplicates/Videos/x.mp4",
		Expect: p.expect("users/ziggy/Videos/x.mp4"),
		Keeper: &Keeper{Path: "users/ziggy/_duplicates/Mixed/x.mp4", Expect: p.expect("users/ziggy/_duplicates/Mixed/x.mp4")},
	}))
	if err == nil || !strings.Contains(err.Error(), "inside the duplicates folder") {
		t.Fatalf("got %v, want rejected: keeper inside the duplicates folder", err)
	}
}

// Companions may only be the item's own ._ sidecar: not the keeper, not
// some other folder, not a path nested under the destination.
func TestSafetyCompanionsAreOnlySidecars(t *testing.T) {
	p := newPool(t, 2)
	p.write(0, "users/ziggy/Mixed/x.mp4", "same")
	p.write(0, "users/ziggy/Videos/x.mp4", "same")
	p.write(0, "users/ziggy/Documents/thesis.docx", "unique work")
	p.write(0, "users/ziggy/a.txt", "a")
	p.write(1, "users/ziggy/b.txt", "b")
	s := p.service(t.TempDir())
	gather := func(with Item) *Plan {
		return basePlan(Op{
			ID: "g", Kind: KindGather, From: "users/ziggy/Mixed/x.mp4", To: "users/ziggy/_duplicates/Mixed/x.mp4",
			Expect: p.expect("users/ziggy/Mixed/x.mp4"), With: []Item{with},
			Keeper: &Keeper{Path: "users/ziggy/Videos/x.mp4", Expect: p.expect("users/ziggy/Videos/x.mp4")},
		})
	}
	cases := map[string]*Plan{
		"keeper as companion": gather(Item{From: "users/ziggy/Videos/x.mp4", To: "users/ziggy/_duplicates/Videos/x.mp4", Expect: p.expect("users/ziggy/Videos/x.mp4")}),
		"folder as companion": gather(Item{From: "users/ziggy/Documents", To: "users/ziggy/_duplicates/Documents", Expect: p.expect("users/ziggy/Documents")}),
		"nested destination": basePlan(Op{ID: "m", Kind: KindMove, From: "users/ziggy/a.txt", To: "users/ziggy/D",
			Expect: p.expect("users/ziggy/a.txt"),
			With:   []Item{{From: "users/ziggy/b.txt", To: "users/ziggy/D/b.txt", Expect: p.expect("users/ziggy/b.txt")}}}),
	}
	for name, plan := range cases {
		if err := importErr(t, s, plan); err == nil || !strings.Contains(err.Error(), "sidecar") {
			t.Errorf("%s: got %v, want rejected (companions are only sidecars)", name, err)
		}
	}
}

// A keeper reached through a symlinked folder that points back at the
// duplicate's own folder is the duplicate itself: refused, not gathered.
func TestSafetyKeeperThroughSymlinkRefused(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/Mixed/x.mp4", "only copy")
	if err := os.Symlink("Mixed", filepath.Join(p.rc.Branches[0], "users/ziggy/Videos")); err != nil {
		t.Fatal(err)
	}
	s := p.service(t.TempDir())
	e := p.expect("users/ziggy/Mixed/x.mp4")
	importPlan(t, s, basePlan(Op{
		ID: "g", Kind: KindGather, From: "users/ziggy/Mixed/x.mp4", To: "users/ziggy/_duplicates/Mixed/x.mp4",
		Expect: e, Keeper: &Keeper{Path: "users/ziggy/Videos/x.mp4", Expect: e},
	}))
	runAll(t, s, "test-plan")
	if v := opView(t, s, "test-plan", "g"); v.State != StateFailed {
		t.Fatalf("state %s %q, want refused", v.State, v.Msg)
	}
	if !p.exists(0, "users/ziggy/Mixed/x.mp4") {
		t.Fatal("the only copy was gathered")
	}
}

// A symlinked folder can't smuggle a protected tree past the protect rule.
func TestSafetyProtectedTreeThroughSymlinkRefused(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "Plex/Films/Heat.mkv", "film")
	p.mkdir(0, "users/ziggy")
	if err := os.Symlink("../../Plex", filepath.Join(p.rc.Branches[0], "users/ziggy/plexlink")); err != nil {
		t.Fatal(err)
	}
	s := p.service(t.TempDir())
	// The planner can't even describe it without following the link.
	mt, kids := int64(1), 1
	importPlan(t, s, basePlan(Op{ID: "m", Kind: KindMove, From: "users/ziggy/plexlink/Films", To: "users/ziggy/Films",
		Expect: Expect{Type: "dir", MtimeNs: &mt, Children: &kids}}))
	runAll(t, s, "test-plan")
	if v := opView(t, s, "test-plan", "m"); v.State != StateFailed || !strings.Contains(v.Msg, "symbolic link") {
		t.Fatalf("state %s %q, want refused because of the symlink", v.State, v.Msg)
	}
	if !p.exists(0, "Plex/Films/Heat.mkv") {
		t.Fatal("a protected folder moved through a symlink")
	}
}

// Undo only moves back the very folder this op moved, not whatever sits at
// its destination now.
func TestSafetyUndoChecksIdentity(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/D1/a", "a")
	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(Op{ID: "m", Kind: KindMove, From: "users/ziggy/D1", To: "users/ziggy/T", Expect: p.expect("users/ziggy/D1")}))
	runAll(t, s, "test-plan")
	b := p.rc.Branches[0]
	_ = os.Rename(filepath.Join(b, "users/ziggy/T"), filepath.Join(b, "users/ziggy/T2"))
	p.write(0, "users/ziggy/T/other-project/file", "someone else's folder")
	out, _ := collect()
	_ = s.Undo(context.Background(), "test-plan", Selection{All: true}, "test", out)
	if v := opView(t, s, "test-plan", "m"); v.State != StateDone || !strings.Contains(v.Msg, "isn't what this op moved") {
		t.Fatalf("state %s %q, want still done: not the same folder", v.State, v.Msg)
	}
	if p.exists(0, "users/ziggy/D1/other-project/file") {
		t.Fatal("undo moved an unrelated folder")
	}
}

// A plan whose journal can't be read shows its ops as unknown and can't
// be deleted.
func TestSafetyUnreadableJournalBlocksDelete(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/a.txt", "a")
	data := t.TempDir()
	s1 := p.service(data)
	importPlan(t, s1, basePlan(Op{ID: "a", Kind: KindMove, From: "users/ziggy/a.txt", To: "users/ziggy/In/a.txt", Expect: p.expect("users/ziggy/a.txt")}))
	runAll(t, s1, "test-plan")
	s1.Close()
	jp := filepath.Join(data, "organise", "test-plan", "journal.jsonl")
	b, _ := os.ReadFile(jp)
	lines := strings.Split(string(b), "\n")
	lines[1] = "\x00\x00\x00\x00"
	_ = os.WriteFile(jp, []byte(strings.Join(lines, "\n")), 0o600)
	s2 := p.service(data)
	if v := opView(t, s2, "test-plan", "a"); v.State != StateUnknown {
		t.Errorf("state %s, want unknown", v.State)
	}
	if err := s2.Delete("test-plan"); err == nil {
		t.Fatal("deleted a plan whose journal can't be read")
	}
}

// A resolved op stays resolved across a restart.
func TestSafetyResolveSurvivesRestart(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/a.txt", "a")
	data := t.TempDir()
	s1 := p.service(data)
	importPlan(t, s1, basePlan(Op{ID: "a", Kind: KindMove, From: "users/ziggy/a.txt", To: "users/ziggy/In/a.txt", Expect: p.expect("users/ziggy/a.txt")}))
	s1.Close()
	j, _, _ := openJournal(filepath.Join(data, "organise", "test-plan", "journal.jsonl"))
	st := Step{Action: actRename, Branch: p.rc.Branches[0], From: "users/ziggy/a.txt", To: "users/ziggy/In/a.txt"}
	_, _ = j.append(Record{Type: recBegin, Op: "a", Run: "r1", Mode: modeRun, Prev: StatePending, Steps: []Step{st}}, true)
	_, _ = j.append(Record{Type: recDo, Op: "a", Run: "r1", N: 1, Step: &st}, true)
	_ = j.close()
	s2 := p.service(data)
	if err := s2.Resolve("test-plan", "a", "test"); err != nil {
		t.Fatal(err)
	}
	s2.Close()
	s3 := p.service(data)
	if v := opView(t, s3, "test-plan", "a"); v.State != StatePending {
		t.Fatalf("after restart: %s %q, want pending (resolved)", v.State, v.Msg)
	}
}

// A Recover interrupted part-way through recovering an interrupted run:
// the next Recover still restores the original layout.
func TestSafetyInterruptedRecoverRecovers(t *testing.T) {
	p := newPool(t, 2)
	p.write(0, "users/ziggy/Set/a", "a")
	p.write(1, "users/ziggy/Set/b", "b")
	p.mkdir(0, "users/ziggy/New")
	p.mkdir(1, "users/ziggy/New")
	layout := p.layout()
	data := t.TempDir()
	s1 := p.service(data)
	importPlan(t, s1, basePlan(Op{ID: "set", Kind: KindMove, From: "users/ziggy/Set", To: "users/ziggy/New/Set", Expect: p.expect("users/ziggy/Set")}))
	s1.Close()

	j, _, err := openJournal(filepath.Join(data, "organise", "test-plan", "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	eng := p.engine()
	b0, b1 := p.rc.Branches[0], p.rc.Branches[1]
	fwd := []Step{
		{Action: actRename, Branch: b0, From: "users/ziggy/Set", To: "users/ziggy/New/Set"},
		{Action: actRename, Branch: b1, From: "users/ziggy/Set", To: "users/ziggy/New/Set"},
	}
	_, _ = j.append(Record{Type: recBegin, Op: "set", Run: "r1", Mode: modeRun, Prev: StatePending, Steps: fwd}, true)
	for i := range fwd {
		_, _ = j.append(Record{Type: recDo, Op: "set", Run: "r1", N: i + 1, Step: &fwd[i]}, true)
		if _, err := eng.apply(&fwd[i], involve(fwd)); err != nil {
			t.Fatal(err)
		}
		_, _ = j.append(Record{Type: recDid, Op: "set", Run: "r1", N: i + 1, Step: &fwd[i]}, true)
	}
	// Crash. A Recover starts and gets through one drive, then crashes too.
	back := []Step{fwd[1].inverse(), fwd[0].inverse()}
	_, _ = j.append(Record{Type: recBegin, Op: "set", Run: "r2", Mode: modeRecover, Prev: StateAttention, Steps: back}, false)
	_, _ = j.append(Record{Type: recDo, Op: "set", Run: "r2", N: 1, Step: &back[0]}, true)
	if _, err := eng.apply(&back[0], involve(append(append([]Step{}, fwd...), back...))); err != nil {
		t.Fatal(err)
	}
	_, _ = j.append(Record{Type: recDid, Op: "set", Run: "r2", N: 1, Step: &back[0]}, true)
	_, _ = j.append(Record{Type: recDo, Op: "set", Run: "r2", N: 2, Step: &back[1]}, true)
	_ = j.close()

	s3 := p.service(data)
	if v := opView(t, s3, "test-plan", "set"); v.State != StateAttention {
		t.Fatalf("after restart: %s, want attention", v.State)
	}
	out, lines := collect()
	if err := s3.Recover(context.Background(), "test-plan", "set", "test", out); err != nil {
		t.Fatalf("recover: %v\n%s", err, strings.Join(*lines, "\n"))
	}
	if v := opView(t, s3, "test-plan", "set"); v.State != StatePending {
		t.Fatalf("after recover: %s %q, want pending", v.State, v.Msg)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("recover didn't restore the layout:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(layout, "\n"))
	}
}

// A duplicate's ._ sidecar holds Mac metadata (tags, resource forks): it
// must match the keeper's, unless the plan explicitly moves it anyway.
func TestSafetySidecarMustMatchKeeper(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/Mixed/x.mp4", "same")
	p.write(0, "users/ziggy/Mixed/._x.mp4", "tags: red")
	p.write(0, "users/ziggy/Videos/x.mp4", "same")
	p.write(0, "users/ziggy/Videos/._x.mp4", "tags: blue")
	p.write(0, "users/ziggy/Mixed/y.mp4", "other")
	p.write(0, "users/ziggy/Mixed/._y.mp4", "rsrc")
	p.write(0, "users/ziggy/Videos/y.mp4", "other")
	p.write(0, "users/ziggy/Mixed/z.mp4", "zzz")
	p.write(0, "users/ziggy/Mixed/._z.mp4", "left out of the plan")
	p.write(0, "users/ziggy/Videos/z.mp4", "zzz")
	gather := func(name, sidecar string, withSide bool) Op {
		op := Op{ID: strings.TrimSuffix(name, ".mp4"), Kind: KindGather,
			From: "users/ziggy/Mixed/" + name, To: "users/ziggy/_duplicates/Mixed/" + name,
			Expect: p.expect("users/ziggy/Mixed/" + name),
			Keeper: &Keeper{Path: "users/ziggy/Videos/" + name, Expect: p.expect("users/ziggy/Videos/" + name), Sidecar: sidecar}}
		if withSide {
			op.With = []Item{{From: "users/ziggy/Mixed/._" + name, To: "users/ziggy/_duplicates/Mixed/._" + name,
				Expect: p.expect("users/ziggy/Mixed/._" + name)}}
		}
		return op
	}
	plan := basePlan(gather("x.mp4", "", true), gather("y.mp4", "move", true), gather("z.mp4", "", false))
	s := p.service(t.TempDir())
	importPlan(t, s, plan)
	runAll(t, s, "test-plan")
	if v := opView(t, s, "test-plan", "x"); v.State != StateFailed || !strings.Contains(v.Msg, "sidecar") {
		t.Errorf("differing sidecar: %s %q, want refused", v.State, v.Msg)
	}
	if v := opView(t, s, "test-plan", "y"); v.State != StateDone {
		t.Errorf("sidecar moved by choice: %s %q, want done", v.State, v.Msg)
	}
	if v := opView(t, s, "test-plan", "z"); v.State != StateFailed || !strings.Contains(v.Msg, "left behind") {
		t.Errorf("sidecar missing from the plan: %s %q, want refused", v.State, v.Msg)
	}
}

func TestSafetyEmptyFilesAreNotGathered(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/Mixed/__init__.py", "")
	p.write(0, "users/ziggy/Videos/__init__.py", "")
	s := p.service(t.TempDir())
	err := importErr(t, s, basePlan(Op{
		ID: "g", Kind: KindGather, From: "users/ziggy/Mixed/__init__.py", To: "users/ziggy/_duplicates/Mixed/__init__.py",
		Expect: p.expect("users/ziggy/Mixed/__init__.py"),
		Keeper: &Keeper{Path: "users/ziggy/Videos/__init__.py", Expect: p.expect("users/ziggy/Videos/__init__.py")},
	}))
	if err == nil || !strings.Contains(err.Error(), "empty files") {
		t.Fatalf("got %v, want rejected: empty files", err)
	}
}

// Without a duplicates folder in the root's config nothing is gathered: a
// plan can't name its own (it might be another plan's, or real data).
func TestSafetyGatherNeedsTheRootsDuplicatesFolder(t *testing.T) {
	p := newPool(t, 1)
	p.rc.Duplicates = ""
	p.write(0, "users/ziggy/Mixed/x.mp4", "same")
	p.write(0, "users/ziggy/Videos/x.mp4", "same")
	s := p.service(t.TempDir())
	err := importErr(t, s, basePlan(Op{
		ID: "g", Kind: KindGather, From: "users/ziggy/Mixed/x.mp4", To: "users/ziggy/_duplicates/Mixed/x.mp4",
		Expect: p.expect("users/ziggy/Mixed/x.mp4"),
		Keeper: &Keeper{Path: "users/ziggy/Videos/x.mp4", Expect: p.expect("users/ziggy/Videos/x.mp4")},
	}))
	if err == nil || !strings.Contains(err.Error(), "no duplicates folder configured") {
		t.Fatalf("got %v, want rejected: no duplicates folder configured", err)
	}
}

// A keeper in a download folder (which an app may clean out) doesn't count.
func TestSafetyTransientKeeperRejected(t *testing.T) {
	p := newPool(t, 1)
	p.rc.Transient = []string{"Plex/Torrents"}
	p.write(0, "users/ziggy/Mixed/film.mkv", "film")
	p.write(0, "Plex/Torrents/Movies/film.mkv", "film")
	s := p.service(t.TempDir())
	err := importErr(t, s, basePlan(Op{
		ID: "g", Kind: KindGather, From: "users/ziggy/Mixed/film.mkv", To: "users/ziggy/_duplicates/Mixed/film.mkv",
		Expect: p.expect("users/ziggy/Mixed/film.mkv"),
		Keeper: &Keeper{Path: "Plex/Torrents/Movies/film.mkv", Expect: p.expect("Plex/Torrents/Movies/film.mkv")},
	}))
	if err == nil || !strings.Contains(err.Error(), "can vanish on their own") {
		t.Fatalf("got %v, want rejected: transient keeper", err)
	}
}
