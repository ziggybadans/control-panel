package organise

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// --- fixtures ---------------------------------------------------------------

type pool struct {
	t  *testing.T
	rc RootConfig
}

func newPool(t *testing.T, drives int) *pool {
	t.Helper()
	base := t.TempDir()
	rc := RootConfig{Name: "pool", Path: base, folders: true, Pin: []string{"users", "users/ziggy"}, Protect: []string{"Plex"},
		Duplicates: "users/ziggy/_duplicates"}
	for i := 1; i <= drives; i++ {
		d := filepath.Join(base, "disk"+string(rune('0'+i)))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		rc.Branches = append(rc.Branches, d)
	}
	return &pool{t: t, rc: rc}
}

var fixedTime = time.Date(2024, 4, 28, 10, 0, 0, 123456789, time.UTC)

func (p *pool) write(drive int, rel, content string) {
	p.t.Helper()
	path := filepath.Join(p.rc.Branches[drive], filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		p.t.Fatal(err)
	}
	if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pool) mkdir(drive int, rel string) {
	p.t.Helper()
	if err := os.MkdirAll(filepath.Join(p.rc.Branches[drive], filepath.FromSlash(rel)), 0o755); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pool) exists(drive int, rel string) bool {
	_, err := os.Lstat(filepath.Join(p.rc.Branches[drive], filepath.FromSlash(rel)))
	return err == nil
}

func (p *pool) engine() *engine {
	r := inspectRoot(p.rc)
	if r.Problem != "" {
		p.t.Fatalf("root problem: %s", r.Problem)
	}
	return &engine{root: &r}
}

func (p *pool) expect(rel string) Expect {
	p.t.Helper()
	eng := p.engine()
	idx, stats, err := eng.locate(rel)
	if err != nil || len(idx) == 0 {
		p.t.Fatalf("expect %s: not found", rel)
	}
	e := Expect{Type: stats[0].Type}
	if e.Type == "file" {
		size, mt := stats[0].Size, stats[0].MtimeNs
		e.Size, e.MtimeNs = &size, &mt
	} else {
		shown := mergedMtime(stats) // what the planner sees through mergerfs
		e.MtimeNs = &shown
		n, _ := eng.countChildren(idx, rel)
		e.Children = &n
	}
	return e
}

// contents is every regular file's content across all drives, as a
// multiset of hashes: the engine must never change it.
func (p *pool) contents() map[string]int {
	p.t.Helper()
	out := map[string]int{}
	for _, b := range p.rc.Branches {
		_ = filepath.Walk(b, func(path string, fi os.FileInfo, err error) error {
			if err != nil || !fi.Mode().IsRegular() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				p.t.Fatal(err)
			}
			sum := sha256.Sum256(data)
			out[hex.EncodeToString(sum[:])]++
			return nil
		})
	}
	return out
}

// layout is every path on every drive (files with their content hash).
func (p *pool) layout() []string {
	p.t.Helper()
	var out []string
	for i, b := range p.rc.Branches {
		_ = filepath.Walk(b, func(path string, fi os.FileInfo, err error) error {
			if err != nil || path == b {
				return nil
			}
			rel, _ := filepath.Rel(b, path)
			line := string(rune('0'+i)) + ":" + filepath.ToSlash(rel)
			if fi.Mode().IsRegular() {
				data, _ := os.ReadFile(path)
				sum := sha256.Sum256(data)
				line += "=" + hex.EncodeToString(sum[:4])
			} else if fi.IsDir() {
				line += "/"
			}
			out = append(out, line)
			return nil
		})
	}
	sort.Strings(out)
	return out
}

func sameContents(t *testing.T, before, after map[string]int) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("file contents changed: %d distinct before, %d after", len(before), len(after))
	}
	for k, v := range before {
		if after[k] != v {
			t.Fatalf("file contents changed: %s x%d before, x%d after", k[:8], v, after[k])
		}
	}
}

func basePlan(ops ...Op) *Plan {
	return &Plan{
		Format: Format, Version: Version, ID: "test-plan", Title: "Test", Root: "pool",
		DuplicatesDir: "users/ziggy/_duplicates",
		Batches:       []Batch{{ID: "b1", Title: "Batch one", Ops: ops}},
	}
}

func (p *pool) service(dataDir string) *Service {
	p.t.Helper()
	s, err := New(dataDir, []RootConfig{p.rc})
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(s.Close)
	return s
}

func importPlan(t *testing.T, s *Service, plan *Plan) {
	t.Helper()
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Import(data, "test"); err != nil {
		t.Fatalf("import: %v", err)
	}
}

func opView(t *testing.T, s *Service, plan, op string) OpView {
	t.Helper()
	page, err := s.Ops(plan, OpFilter{Query: op, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range page.Ops {
		if v.ID == op {
			return v
		}
	}
	t.Fatalf("op %s not found", op)
	return OpView{}
}

func collect() (func(string), *[]string) {
	var lines []string
	return func(l string) { lines = append(lines, l) }, &lines
}

// --- validation ---------------------------------------------------------------

func TestValidateRejectsUnsafePlans(t *testing.T) {
	size, mt, kids := int64(10), int64(1), 2
	file := Expect{Type: "file", Size: &size, MtimeNs: &mt}
	dir := Expect{Type: "dir", MtimeNs: &mt, Children: &kids}
	mv := func(from, to string, e Expect) Op {
		return Op{ID: "op1", Kind: KindMove, From: from, To: to, Expect: e}
	}
	rules := &Rules{Protect: []string{"Plex"}, Pin: []string{"users", "users/ziggy"}, Duplicates: "users/ziggy/_duplicates"}

	cases := []struct {
		name string
		plan *Plan
		want string
	}{
		{"absolute path", basePlan(mv("/etc/passwd", "users/ziggy/x", file)), "must be relative"},
		{"dot-dot", basePlan(mv("users/../etc", "users/ziggy/x", dir)), `".."`},
		{"into itself", basePlan(mv("users/ziggy/A", "users/ziggy/A/B", dir)), "into itself"},
		{"protected source", basePlan(mv("Plex/Media/Films", "users/ziggy/Films", dir)), "protected"},
		{"protected destination", basePlan(mv("users/ziggy/x", "Plex/x", file)), "protected"},
		{"moves a pinned folder", basePlan(mv("users/ziggy", "users/zig", dir)), "pinned"},
		{"file without size", basePlan(mv("users/ziggy/a", "users/ziggy/b", Expect{Type: "file", MtimeNs: &mt})), "need a size"},
		{"move into duplicates", basePlan(mv("users/ziggy/a", "users/ziggy/_duplicates/a", file)), "only gather ops"},
		{"gather without keeper", basePlan(Op{ID: "g", Kind: KindGather, From: "users/ziggy/a", To: "users/ziggy/_duplicates/a", Expect: file}), "need a keeper"},
		{"gather outside duplicates", basePlan(Op{ID: "g", Kind: KindGather, From: "users/ziggy/a", To: "users/ziggy/b", Expect: file,
			Keeper: &Keeper{Path: "users/ziggy/k", Expect: file}}), "must be inside"},
		{"duplicate op ids", basePlan(mv("users/ziggy/a", "users/ziggy/b", file), mv("users/ziggy/c", "users/ziggy/d", file)), "duplicate op id"},
		{"same destination twice", basePlan(
			Op{ID: "a", Kind: KindMove, From: "users/ziggy/a", To: "users/ziggy/x", Expect: file},
			Op{ID: "b", Kind: KindMove, From: "users/ziggy/b", To: "users/ziggy/x", Expect: file}), "already the destination"},
		{"keepers gathered as each other's duplicate", basePlan(
			Op{ID: "a", Kind: KindGather, From: "users/ziggy/a", To: "users/ziggy/_duplicates/a", Expect: file, Keeper: &Keeper{Path: "users/ziggy/b", Expect: file}},
			Op{ID: "b", Kind: KindGather, From: "users/ziggy/b", To: "users/ziggy/_duplicates/b", Expect: file, Keeper: &Keeper{Path: "users/ziggy/a", Expect: file}}),
			"is itself gathered"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := c.plan.Validate(rules)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("got %v, want a validation error", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q doesn't mention %q", err, c.want)
			}
		})
	}

	ok := basePlan(mv("users/ziggy/Backups/Old (1-2-2024)", "users/ziggy/Backups/Old/2024-02-01", dir))
	if _, err := ok.Validate(rules); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}
}

func TestParseRejectsUnknownFields(t *testing.T) {
	_, err := Parse(strings.NewReader(`{"format":"control-panel/organise-plan","version":1,"overwrite":true}`))
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("got %v, want unknown field error", err)
	}
}

// --- the rename primitive -------------------------------------------------------

func TestRenameNoReplaceNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	_ = os.WriteFile(a, []byte("A"), 0o644)
	_ = os.WriteFile(b, []byte("B"), 0o644)
	err := renameNoReplace(a, b)
	if !errors.Is(err, syscall.EEXIST) {
		t.Fatalf("got %v, want EEXIST", err)
	}
	if got, _ := os.ReadFile(b); string(got) != "B" {
		t.Fatalf("destination was overwritten: %q", got)
	}
	if got, _ := os.ReadFile(a); string(got) != "A" {
		t.Fatalf("source changed: %q", got)
	}
}

// --- running ----------------------------------------------------------------------

func TestMoveFileCreatesFoldersAndUndoes(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/loose.txt", "hello")
	// Own group first: macOS silently drops setgid for a group you're not in.
	home := filepath.Join(p.rc.Branches[0], "users/ziggy")
	if err := os.Chown(home, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if os.Chmod(home, os.ModeSetgid|0o775) != nil { // some sandboxes forbid setgid
		_ = os.Chmod(home, 0o775)
	}
	hfi, _ := os.Stat(home)
	setgid := hfi.Mode()&os.ModeSetgid != 0
	before, layout := p.contents(), p.layout()

	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(Op{ID: "loose", Kind: KindMove, From: "users/ziggy/loose.txt",
		To: "users/ziggy/Inbox/2024/loose.txt", Expect: p.expect("users/ziggy/loose.txt")}))
	out, _ := collect()
	if err := s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if v := opView(t, s, "test-plan", "loose"); v.State != StateDone || !v.CanUndo {
		t.Fatalf("state %s (%s), want done", v.State, v.Msg)
	}
	if !p.exists(0, "users/ziggy/Inbox/2024/loose.txt") || p.exists(0, "users/ziggy/loose.txt") {
		t.Fatal("file didn't move")
	}
	// New folders copy the permissions of the folder they were made in.
	fi, _ := os.Stat(filepath.Join(p.rc.Branches[0], "users/ziggy/Inbox/2024"))
	if fi.Mode().Perm() != 0o775 || (setgid && fi.Mode()&os.ModeSetgid == 0) {
		t.Fatalf("new folder mode %v, want 0775 (setgid: %v)", fi.Mode(), setgid)
	}
	sameContents(t, before, p.contents())

	if err := s.Undo(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if v := opView(t, s, "test-plan", "loose"); v.State != StateUndone {
		t.Fatalf("state %s, want undone", v.State)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("undo didn't restore the layout:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(layout, "\n"))
	}
}

func TestMoveFolderSpanningDrives(t *testing.T) {
	p := newPool(t, 2)
	p.write(0, "users/ziggy/Backups/Desktop PC (28-04-2024)/a.txt", "a")
	p.write(1, "users/ziggy/Backups/Desktop PC (28-04-2024)/b.txt", "b")
	p.mkdir(1, "users/ziggy/Backups")
	before, layout := p.contents(), p.layout()

	s := p.service(t.TempDir())
	from := "users/ziggy/Backups/Desktop PC (28-04-2024)"
	importPlan(t, s, basePlan(Op{ID: "void", Kind: KindMove, From: from,
		To: "users/ziggy/Backups/Desktop PC/2024-04-28", Expect: p.expect(from)}))
	out, _ := collect()
	if err := s.Run(context.Background(), "test-plan", Selection{Batches: []string{"b1"}}, "test", out); err != nil {
		t.Fatalf("run: %v", err)
	}
	for d := range 2 {
		if p.exists(d, from) || !p.exists(d, "users/ziggy/Backups/Desktop PC/2024-04-28") {
			t.Fatalf("drive %d not renamed", d)
		}
	}
	sameContents(t, before, p.contents())
	if err := s.Undo(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("undo didn't restore the layout:\n%s", strings.Join(got, "\n"))
	}
}

func TestRefusesTakenDestinationOnAnotherDrive(t *testing.T) {
	p := newPool(t, 2)
	p.write(0, "users/ziggy/a.txt", "a")
	p.write(1, "users/ziggy/Inbox/a.txt", "a different file")
	before := p.contents()
	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(Op{ID: "a", Kind: KindMove, From: "users/ziggy/a.txt", To: "users/ziggy/Inbox/a.txt", Expect: p.expect("users/ziggy/a.txt")}))
	out, _ := collect()
	_ = s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out)
	v := opView(t, s, "test-plan", "a")
	if v.State != StateFailed || !strings.Contains(v.Msg, "already exists") {
		t.Fatalf("state %s %q, want refused: already exists", v.State, v.Msg)
	}
	if !p.exists(0, "users/ziggy/a.txt") {
		t.Fatal("source moved anyway")
	}
	sameContents(t, before, p.contents())
}

func TestRefusesSourcesThatChanged(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/a.txt", "a")
	p.write(0, "users/ziggy/b.txt", "b")
	p.write(0, "users/ziggy/Dir/x", "x")
	plan := basePlan(
		Op{ID: "a", Kind: KindMove, From: "users/ziggy/a.txt", To: "users/ziggy/A/a.txt", Expect: p.expect("users/ziggy/a.txt")},
		Op{ID: "b", Kind: KindMove, From: "users/ziggy/b.txt", To: "users/ziggy/B/b.txt", Expect: p.expect("users/ziggy/b.txt")},
		Op{ID: "d", Kind: KindMove, From: "users/ziggy/Dir", To: "users/ziggy/D/Dir", Expect: p.expect("users/ziggy/Dir")},
	)
	p.write(0, "users/ziggy/a.txt", "grown")                                                     // size changed
	_ = os.Chtimes(filepath.Join(p.rc.Branches[0], "users/ziggy/b.txt"), time.Now(), time.Now()) // modified
	p.write(0, "users/ziggy/Dir/y", "new")                                                       // a new entry
	before := p.contents()

	s := p.service(t.TempDir())
	importPlan(t, s, plan)
	out, _ := collect()
	_ = s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out)
	// A folder's mtime only moves in coarse kernel ticks, so a quick edit
	// may leave it unchanged; the entry count catches that case.
	for op, want := range map[string][]string{"a": {"changed size"}, "b": {"modified"}, "d": {"changed since", "entries"}} {
		v := opView(t, s, "test-plan", op)
		hit := false
		for _, w := range want {
			hit = hit || strings.Contains(v.Msg, w)
		}
		if v.State != StateFailed || !hit {
			t.Errorf("op %s: %s %q, want refused mentioning %q", op, v.State, v.Msg, want)
		}
	}
	sameContents(t, before, p.contents())
}

func TestPartialFailureRollsBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based failure injection needs a non-root user")
	}
	p := newPool(t, 2)
	p.write(0, "users/ziggy/Set/a", "a")
	p.write(1, "users/ziggy/Set/b", "b")
	p.mkdir(0, "users/ziggy/Dest")
	p.mkdir(1, "users/ziggy/Dest")
	locked := filepath.Join(p.rc.Branches[1], "users/ziggy/Dest")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	before, layout := p.contents(), p.layout()

	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(Op{ID: "set", Kind: KindMove, From: "users/ziggy/Set", To: "users/ziggy/Dest/Set", Expect: p.expect("users/ziggy/Set")}))
	out, _ := collect()
	_ = s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out)
	v := opView(t, s, "test-plan", "set")
	if v.State != StateFailed || !strings.Contains(v.Msg, "put back") {
		t.Fatalf("state %s %q, want failed and put back", v.State, v.Msg)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("rollback didn't restore the layout:\n%s", strings.Join(got, "\n"))
	}
	sameContents(t, before, p.contents())
}

func TestCompanionTravelsWithItsFile(t *testing.T) {
	p := newPool(t, 2)
	p.write(0, "users/ziggy/Mixed/clip.mp4", "clip")
	p.write(1, "users/ziggy/Mixed/._clip.mp4", "sidecar")
	p.write(0, "users/ziggy/Videos/clip.mp4", "clip")
	p.write(0, "users/ziggy/Videos/._clip.mp4", "sidecar") // the keeper's matching sidecar
	before := p.contents()
	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(Op{
		ID: "dup", Kind: KindGather, From: "users/ziggy/Mixed/clip.mp4", To: "users/ziggy/_duplicates/Mixed/clip.mp4",
		Expect: p.expect("users/ziggy/Mixed/clip.mp4"),
		With: []Item{{From: "users/ziggy/Mixed/._clip.mp4", To: "users/ziggy/_duplicates/Mixed/._clip.mp4",
			Expect: p.expect("users/ziggy/Mixed/._clip.mp4")}},
		Keeper: &Keeper{Path: "users/ziggy/Videos/clip.mp4", Expect: p.expect("users/ziggy/Videos/clip.mp4")},
	}))
	out, _ := collect()
	if err := s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !p.exists(0, "users/ziggy/_duplicates/Mixed/clip.mp4") || !p.exists(1, "users/ziggy/_duplicates/Mixed/._clip.mp4") {
		t.Fatal("file or companion not gathered")
	}
	if !p.exists(0, "users/ziggy/Videos/clip.mp4") {
		t.Fatal("keeper moved")
	}
	sameContents(t, before, p.contents())
}

func TestGatherVerifiesTheKeeper(t *testing.T) {
	p := newPool(t, 2)
	p.write(1, "users/ziggy/Mixed/same.mp4", "identical bytes")
	p.write(0, "users/ziggy/Videos/same.mp4", "identical bytes")
	p.write(1, "users/ziggy/Mixed/differ.mp4", "AAAAAAAAAA")
	p.write(0, "users/ziggy/Videos/differ.mp4", "AAAAABAAAA")
	p.write(1, "users/ziggy/Mixed/orphan.mp4", "no keeper")
	p.write(0, "users/ziggy/Videos/orphan.mp4", "no keeper")
	gather := func(name string) Op {
		return Op{ID: strings.TrimSuffix(name, ".mp4"), Kind: KindGather,
			From: "users/ziggy/Mixed/" + name, To: "users/ziggy/_duplicates/Mixed/" + name,
			Expect: p.expect("users/ziggy/Mixed/" + name),
			Keeper: &Keeper{Path: "users/ziggy/Videos/" + name, Expect: p.expect("users/ziggy/Videos/" + name)}}
	}
	plan := basePlan(gather("same.mp4"), gather("differ.mp4"), gather("orphan.mp4"))
	if err := os.Remove(filepath.Join(p.rc.Branches[0], "users/ziggy/Videos/orphan.mp4")); err != nil {
		t.Fatal(err)
	}
	before := p.contents()
	s := p.service(t.TempDir())
	importPlan(t, s, plan)
	out, _ := collect()
	_ = s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out)

	if v := opView(t, s, "test-plan", "same"); v.State != StateDone {
		t.Errorf("identical copy: %s %q, want done", v.State, v.Msg)
	}
	if v := opView(t, s, "test-plan", "differ"); v.State != StateFailed || !strings.Contains(v.Msg, "differ at byte 5") {
		t.Errorf("different copy: %s %q, want refused (differ at byte 5)", v.State, v.Msg)
	}
	if v := opView(t, s, "test-plan", "orphan"); v.State != StateFailed || !strings.Contains(v.Msg, "missing") {
		t.Errorf("copy without keeper: %s %q, want refused (keeper missing)", v.State, v.Msg)
	}
	if !p.exists(1, "users/ziggy/Mixed/differ.mp4") || !p.exists(1, "users/ziggy/Mixed/orphan.mp4") {
		t.Fatal("a refused copy moved")
	}
	sameContents(t, before, p.contents())
}

func TestUndoRefusesWhenTheOriginalIsTakenAgain(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/a.txt", "a")
	s := p.service(t.TempDir())
	importPlan(t, s, basePlan(Op{ID: "a", Kind: KindMove, From: "users/ziggy/a.txt", To: "users/ziggy/In/a.txt", Expect: p.expect("users/ziggy/a.txt")}))
	out, _ := collect()
	if err := s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatal(err)
	}
	p.write(0, "users/ziggy/a.txt", "a new file with the old name")
	before := p.contents()
	_ = s.Undo(context.Background(), "test-plan", Selection{All: true}, "test", out)
	v := opView(t, s, "test-plan", "a")
	if v.State != StateDone || !strings.Contains(v.Msg, "taken again") {
		t.Fatalf("state %s %q, want still done (taken again)", v.State, v.Msg)
	}
	sameContents(t, before, p.contents())
}

func TestStateSurvivesRestart(t *testing.T) {
	p := newPool(t, 2)
	p.write(0, "users/ziggy/Set/a", "a")
	p.write(1, "users/ziggy/Set/b", "b")
	layout := p.layout()
	data := t.TempDir()
	s1 := p.service(data)
	importPlan(t, s1, basePlan(Op{ID: "set", Kind: KindMove, From: "users/ziggy/Set", To: "users/ziggy/New/Set", Expect: p.expect("users/ziggy/Set")}))
	out, _ := collect()
	if err := s1.Run(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatal(err)
	}
	s1.Close()

	s2 := p.service(data)
	if v := opView(t, s2, "test-plan", "set"); v.State != StateDone || !v.CanUndo {
		t.Fatalf("after restart: %s canUndo=%v, want done and undoable", v.State, v.CanUndo)
	}
	if err := s2.Undo(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("undo after restart: %v", err)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("undo didn't restore the layout:\n%s", strings.Join(got, "\n"))
	}
}

// An op interrupted mid-way (the panel died after renaming on one drive)
// comes back as needing attention, and Recover puts it back.
func TestInterruptedRunIsRecovered(t *testing.T) {
	p := newPool(t, 2)
	p.write(0, "users/ziggy/Set/a", "a")
	p.write(1, "users/ziggy/Set/b", "b")
	layout, before := p.layout(), p.contents()
	data := t.TempDir()
	s1 := p.service(data)
	importPlan(t, s1, basePlan(Op{ID: "set", Kind: KindMove, From: "users/ziggy/Set", To: "users/ziggy/New/Set", Expect: p.expect("users/ziggy/Set")}))
	s1.Close()

	// Replay what a run does up to a crash: journal each step, perform it,
	// then die before the second drive.
	j, _, err := openJournal(filepath.Join(data, "organise", "test-plan", "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	eng := p.engine()
	b0 := p.rc.Branches[0]
	steps := []Step{
		{Action: actMkdir, Branch: b0, Path: "users/ziggy/New", Attrs: &DirAttrs{Mode: 0o755, UID: os.Getuid(), GID: os.Getgid()}},
		{Action: actRename, Branch: b0, From: "users/ziggy/Set", To: "users/ziggy/New/Set"},
	}
	planned := append(steps, Step{Action: actRename, Branch: p.rc.Branches[1], From: "users/ziggy/Set", To: "users/ziggy/New/Set"})
	_, _ = j.append(Record{Type: recBegin, Op: "set", Run: "r1", Mode: modeRun, Prev: StatePending, Steps: planned}, true)
	for i := range steps {
		_, _ = j.append(Record{Type: recDo, Op: "set", Run: "r1", N: i + 1, Step: &steps[i]}, true)
		if _, err := eng.apply(&steps[i], involve(steps)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			_, _ = j.append(Record{Type: recDid, Op: "set", Run: "r1", N: i + 1, Step: &steps[i]}, true)
		}
	}
	// A torn final write, as if the power went mid-line.
	_, _ = j.f.WriteString(`{"seq":99,"type":"did","op":"se`)
	_ = j.close()

	s2 := p.service(data)
	v := opView(t, s2, "test-plan", "set")
	if v.State != StateAttention || !strings.Contains(v.Msg, "interrupted") {
		t.Fatalf("after crash: %s %q, want attention (interrupted)", v.State, v.Msg)
	}
	// Running the plan skips it rather than piling on.
	out, _ := collect()
	_ = s2.Run(context.Background(), "test-plan", Selection{All: true}, "test", out)
	if v := opView(t, s2, "test-plan", "set"); v.State != StateAttention {
		t.Fatalf("run touched an op needing attention: %s", v.State)
	}
	if err := s2.Recover(context.Background(), "test-plan", "set", "test", out); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if v := opView(t, s2, "test-plan", "set"); v.State != StatePending {
		t.Fatalf("after recover: %s %q, want pending", v.State, v.Msg)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("recover didn't restore the layout:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(layout, "\n"))
	}
	sameContents(t, before, p.contents())
	// And now it runs normally.
	if err := s2.Run(context.Background(), "test-plan", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("run after recover: %v", err)
	}
}

func TestDeleteKeepsHistoryAndRefusesWithMovesToUndo(t *testing.T) {
	p := newPool(t, 1)
	p.write(0, "users/ziggy/a.txt", "a")
	data := t.TempDir()
	s := p.service(data)
	importPlan(t, s, basePlan(Op{ID: "a", Kind: KindMove, From: "users/ziggy/a.txt", To: "users/ziggy/In/a.txt", Expect: p.expect("users/ziggy/a.txt")}))
	out, _ := collect()
	_ = s.Run(context.Background(), "test-plan", Selection{All: true}, "test", out)
	if err := s.Delete("test-plan"); err == nil {
		t.Fatal("deleted a plan with a done op")
	}
	_ = s.Undo(context.Background(), "test-plan", Selection{All: true}, "test", out)
	if err := s.Delete("test-plan"); err != nil {
		t.Fatalf("delete after undo: %v", err)
	}
	trashed, _ := filepath.Glob(filepath.Join(data, "organise", ".trash", "test-plan-*", "journal.jsonl"))
	if len(trashed) != 1 {
		t.Fatal("the deleted plan's journal wasn't kept")
	}
}

// The sample plan over the mock pool runs end to end, and undoing all of
// it restores the pool exactly.
func TestMockPlanEndToEnd(t *testing.T) {
	data := t.TempDir()
	rc, sample, err := SeedMock(data)
	if err != nil {
		t.Fatal(err)
	}
	p := &pool{t: t, rc: rc}
	layout, before := p.layout(), p.contents()
	s := p.service(data)
	if _, _, err := s.Import(sample, "test"); err != nil {
		t.Fatalf("import sample: %v", err)
	}
	const id = "mock-first-cleanup"
	out, lines := collect()
	if err := s.Check(context.Background(), id, Selection{All: true}, out); err != nil {
		t.Fatal(err)
	}
	if v := opView(t, s, id, "scratch"); v.Check == nil || v.Check.OK {
		t.Fatalf("check passed an edited file: %+v", v.Check)
	}
	if v := opView(t, s, id, "desktop-2024-04-28"); v.Check == nil || !v.Check.OK || v.Check.Drives != 2 {
		t.Fatalf("check of the two-drive set: %+v", v.Check)
	}
	_ = s.Run(context.Background(), id, Selection{All: true}, "test", out)
	want := map[string]OpState{
		"desktop-2024-04-28": StateDone, "desktop-2024-10-12": StateDone,
		"macbook-2026-08-13": StateDone, "server-2024-03-08": StateDone,
		"loose-notes": StateDone, "scratch": StateFailed,
		"dup-gx010001": StateDone, "dup-gx010002": StateDone, "dup-gx010003": StateFailed,
		"empty-old-exports": StateDone, "empty-unused-inner": StateDone, "empty-unused": StateDone,
	}
	for op, st := range want {
		if v := opView(t, s, id, op); v.State != st {
			t.Errorf("%s: %s %q, want %s\n%s", op, v.State, v.Msg, st, strings.Join(*lines, "\n"))
		}
	}
	sameContents(t, before, p.contents())
	if err := s.Undo(context.Background(), id, Selection{All: true}, "test", out); err != nil {
		t.Fatalf("undo all: %v", err)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("undo all didn't restore the pool:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(layout, "\n"))
	}
}
