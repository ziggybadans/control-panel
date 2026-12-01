package organise

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rmdirOp(id, dir string) Op {
	return Op{ID: id, Kind: KindRmdir, From: dir, Expect: Expect{Type: "dir"}}
}

// An rmdir op removes an empty folder from every drive that has it, and
// its undo recreates the folder with its permissions and time.
func TestRmdirRemovesAnEmptyFolderAndUndoRecreatesIt(t *testing.T) {
	p := newPool(t, 2)
	p.write(0, "users/ziggy/keep.txt", "k")
	dir := "users/ziggy/Old Exports"
	p.mkdir(0, dir)
	p.mkdir(1, dir)
	if err := os.Chmod(filepath.Join(p.rc.Branches[0], filepath.FromSlash(dir)), 0o750); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	_ = os.Chtimes(filepath.Join(p.rc.Branches[0], filepath.FromSlash(dir)), when, when)
	before, layout := p.contents(), p.layout()

	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(rmdirOp("old", dir)))
	out, lines := collect()
	if err := s.Check(context.Background(), "test-plan", Selection{All: true}, out); err != nil {
		t.Fatal(err)
	}
	if v := opView(t, s, "test-plan", "old"); v.Check == nil || !v.Check.OK || v.Check.Drives != 2 {
		t.Fatalf("check: %+v", v.Check)
	}
	if err := s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("run: %v\n%s", err, strings.Join(*lines, "\n"))
	}
	if v := opView(t, s, "test-plan", "old"); v.State != StateDone {
		t.Fatalf("state %s %q", v.State, v.Msg)
	}
	if p.exists(0, dir) || p.exists(1, dir) {
		t.Fatal("folder still there")
	}
	sameContents(t, before, p.contents())

	if err := s.Undo(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("undo didn't recreate the folder:\n%s", strings.Join(got, "\n"))
	}
	fi, err := os.Stat(filepath.Join(p.rc.Branches[0], filepath.FromSlash(dir)))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o750 {
		t.Errorf("recreated with mode %v, want 0750", fi.Mode().Perm())
	}
	if !fi.ModTime().Equal(when) {
		t.Errorf("recreated with time %v, want %v", fi.ModTime(), when)
	}
}

// Children go first: a folder holding only an empty folder is removed
// after it, and Undo all recreates the parent before the child.
func TestRmdirChildThenParent(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/keep.txt", "k")
	p.mkdir(0, "users/ziggy/Unused/Empty")
	layout := p.layout()
	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(rmdirOp("child", "users/ziggy/Unused/Empty"), rmdirOp("parent", "users/ziggy/Unused")))
	out, lines := collect()
	if err := s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("run: %v\n%s", err, strings.Join(*lines, "\n"))
	}
	if p.exists(0, "users/ziggy/Unused") {
		t.Fatal("parent still there")
	}
	if err := s.Undo(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("undo all didn't restore both:\n%s", strings.Join(got, "\n"))
	}
}

// A file that appears after the plan was made (or after the check) means
// the folder isn't empty: the op refuses and nothing is removed.
func TestRmdirRefusesWhenSomethingAppeared(t *testing.T) {
	p := newPool(t, 2)
	dir := "users/ziggy/Old Exports"
	p.mkdir(0, dir)
	p.mkdir(1, dir)
	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(rmdirOp("old", dir)))
	p.write(1, dir+"/new.txt", "arrived later")
	before := p.contents()
	out, _ := collect()
	_ = s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out)
	v := opView(t, s, "test-plan", "old")
	if v.State != StateFailed || !strings.Contains(v.Msg, "isn't empty") {
		t.Fatalf("state %s %q, want refused: isn't empty", v.State, v.Msg)
	}
	if !p.exists(0, dir) || !p.exists(1, dir+"/new.txt") {
		t.Fatal("something was removed")
	}
	sameContents(t, before, p.contents())
}

// Between the check and the removal: a file arriving on the second drive
// stops the step there, and the copy already removed is put back.
func TestRmdirRollsBackWhenTheSecondDriveFillsUp(t *testing.T) {
	p := newPool(t, 2)
	dir := "users/ziggy/Old Exports"
	p.mkdir(0, dir)
	p.mkdir(1, dir)
	eng := p.engine()
	op := rmdirOp("old", dir)
	pl, err := eng.plan(context.Background(), &op, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.steps) != 2 {
		t.Fatalf("%d steps, want one per drive", len(pl.steps))
	}
	if happened, err := eng.apply(&pl.steps[0], nil); err != nil || !happened {
		t.Fatalf("first drive: %v %v", happened, err)
	}
	p.write(1, dir+"/late.txt", "late")
	happened, err := eng.apply(&pl.steps[1], nil)
	if err == nil || happened || !strings.Contains(err.Error(), "isn't empty") {
		t.Fatalf("second drive: happened %v err %v, want refused: isn't empty", happened, err)
	}
	if errors.Is(err, errNotEmpty) {
		t.Fatal("the refusal must not look like the lenient 'left in place' case")
	}
	inv := pl.steps[0].inverse()
	if _, err := eng.apply(&inv, nil); err != nil {
		t.Fatalf("putting it back: %v", err)
	}
	if !p.exists(0, dir) || !p.exists(1, dir+"/late.txt") {
		t.Fatal("not restored")
	}
}

// A file, or a symlink to a folder, at that name is never removed.
func TestRmdirRefusesFilesAndSymlinks(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/not-a-folder", "data")
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(p.rc.Branches[0], "users/ziggy/link")); err != nil {
		t.Fatal(err)
	}
	eng := p.engine()
	for _, name := range []string{"users/ziggy/not-a-folder", "users/ziggy/link"} {
		op := rmdirOp("x", name)
		if _, err := eng.plan(context.Background(), &op, false, nil); err == nil || !strings.Contains(err.Error(), "not a folder") {
			t.Errorf("%s: got %v, want refused: not a folder", name, err)
		}
	}
	// And a folder reached through a symlinked parent isn't touched.
	if err := os.MkdirAll(filepath.Join(target, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	op := rmdirOp("x", "users/ziggy/link/inner")
	if _, err := eng.plan(context.Background(), &op, false, nil); err == nil {
		t.Error("planned a removal through a symlink")
	}
	if _, err := os.Stat(filepath.Join(target, "inner")); err != nil {
		t.Fatal("folder behind the symlink was removed")
	}
	if _, err := os.Lstat(filepath.Join(p.rc.Branches[0], "users/ziggy/not-a-folder")); err != nil {
		t.Fatal("file was removed")
	}
}

// The removal acts only on the folder it checked: an empty folder put in
// its place in the meantime (another inode) stays.
func TestRmdirRefusesAnotherFolderInItsPlace(t *testing.T) {
	p := newPool(t, 1)
	dir := "users/ziggy/Old Exports"
	p.mkdir(0, dir)
	eng := p.engine()
	op := rmdirOp("old", dir)
	pl, err := eng.plan(context.Background(), &op, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(p.rc.Branches[0], filepath.FromSlash(dir))
	if err := os.Rename(full, full+" (moved)"); err != nil { // the original stays, under another name
		t.Fatal(err)
	}
	if err := os.Mkdir(full, 0o755); err != nil {
		t.Fatal(err)
	}
	happened, err := eng.apply(&pl.steps[0], nil)
	if err == nil || happened || !strings.Contains(err.Error(), "isn't the folder that was checked") {
		t.Fatalf("happened %v err %v, want refused: not the folder checked", happened, err)
	}
	if !p.exists(0, dir) {
		t.Fatal("the other folder was removed")
	}
	st := pl.steps[0]
	st.Ino = 0
	if _, err := eng.apply(&st, nil); err == nil {
		t.Fatal("removed a folder without a recorded identity")
	}
}

// Never in protected, pinned or duplicates areas; never with a destination,
// a time or an entry count to compare.
func TestValidateRmdirOps(t *testing.T) {
	rules := &Rules{Protect: []string{"Plex"}, Pin: []string{"users", "users/ziggy"}, Duplicates: "users/ziggy/_duplicates"}
	mt, zero := int64(1), 0
	cases := map[string]Op{
		"has a destination":   {ID: "a", Kind: KindRmdir, From: "users/ziggy/x", To: "users/ziggy/y", Expect: Expect{Type: "dir"}},
		"is a file":           {ID: "a", Kind: KindRmdir, From: "users/ziggy/x", Expect: Expect{Type: "file"}},
		"compares a time":     {ID: "a", Kind: KindRmdir, From: "users/ziggy/x", Expect: Expect{Type: "dir", MtimeNs: &mt}},
		"compares a count":    {ID: "a", Kind: KindRmdir, From: "users/ziggy/x", Expect: Expect{Type: "dir", Children: &zero}},
		"protected":           rmdirOp("a", "Plex/Media/Films"),
		"pinned":              rmdirOp("a", "users/ziggy"),
		"above a pinned path": rmdirOp("a", "users"),
		"duplicates folder":   rmdirOp("a", "users/ziggy/_duplicates"),
		"inside duplicates":   rmdirOp("a", "users/ziggy/_duplicates/Media"),
	}
	for name, op := range cases {
		if _, err := basePlan(op).Validate(rules); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := basePlan(rmdirOp("a", "users/ziggy/Backups/Old")).Validate(rules); err != nil {
		t.Errorf("plain rmdir rejected: %v", err)
	}
	// Parent before child: allowed, but warned (the parent would refuse).
	w, err := basePlan(rmdirOp("parent", "users/ziggy/Unused"), rmdirOp("child", "users/ziggy/Unused/Empty")).Validate(rules)
	if err != nil {
		t.Fatal(err)
	}
	if len(w) == 0 || !strings.Contains(strings.Join(w, "\n"), "isn't empty yet") {
		t.Errorf("no warning for parent before child: %q", w)
	}
	w, _ = basePlan(rmdirOp("child", "users/ziggy/Unused/Empty"), rmdirOp("parent", "users/ziggy/Unused")).Validate(rules)
	for _, x := range w {
		if strings.Contains(x, "isn't empty yet") {
			t.Errorf("warned for child before parent: %q", x)
		}
	}
}
