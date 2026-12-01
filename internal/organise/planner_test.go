package organise

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A prune batch lists only folders that held a real file in the earlier
// catalog and hold nothing now, deepest first; never always-empty folders,
// folders holding only Finder files (listed instead), folders holding a
// folder that stays, or excluded areas. The engine runs and undoes it.
func TestPlannerPruneRunsInEngine(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	script, _ := filepath.Abs("../../tools/organise/planner.py")
	if _, err := os.Stat(script); err != nil {
		t.Skip("planner.py not found")
	}
	p := newPool(t, 1)
	root := p.rc.Branches[0]
	A := "users/ziggy/Backups/A/"
	for _, f := range []string{A + "stay.txt", A + "Emptied/x.txt", A + "Emptied/Sub/y.txt", A + "JunkOnly/real.txt",
		A + "JunkOnly/.DS_Store", A + "HoldsKept/z.txt", "users/ziggy/_duplicates/Old/w.txt", "users/ziggy/Media/Lightroom/Old/l.txt"} {
		p.write(0, f, "data "+f)
	}
	p.write(0, A+"RenamedLater/r.txt", "r")
	p.write(0, A+"JunkRenamed/real.txt", "j")
	p.write(0, A+"JunkRenamed/._real.txt", "sidecar")
	p.mkdir(0, A+"AlwaysEmpty")
	p.mkdir(0, A+"HoldsKept/Never")
	work := t.TempDir()
	planner := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(py, append([]string{script, "--work", work, "--root", root}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("planner %s: %v\n%s", args[0], err, out)
		}
		return string(out)
	}
	planner("catalog")
	before := filepath.Join(t.TempDir(), "before.db")
	data, err := os.ReadFile(filepath.Join(work, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(before, data, 0o644); err != nil {
		t.Fatal(err)
	}
	// Empty them the way a plan does: by moving things out (nothing deleted).
	p.mkdir(0, "users/ziggy/Moved")
	for i, f := range []string{A + "Emptied/x.txt", A + "Emptied/Sub/y.txt", A + "JunkOnly/real.txt", A + "HoldsKept/z.txt",
		"users/ziggy/_duplicates/Old/w.txt", "users/ziggy/Media/Lightroom/Old/l.txt", A + "RenamedLater/r.txt", A + "JunkRenamed/real.txt"} {
		if err := os.Rename(filepath.Join(root, f), filepath.Join(root, "users/ziggy/Moved", string(rune('a'+i))+".txt")); err != nil {
			t.Fatal(err)
		}
	}
	// Then a plan renamed two of the emptied folders: prune follows the
	// plan's moves back to where they were in the earlier catalog.
	done := map[string]any{"batches": []any{map[string]any{"ops": []any{
		map[string]any{"kind": "move", "from": A + "RenamedLater", "to": A + "Renamed2"},
		map[string]any{"kind": "move", "from": A + "JunkRenamed", "to": A + "Junk2"},
	}}}}
	donePath := filepath.Join(work, "done-plan.json")
	db, _ := json.Marshal(done)
	_ = os.WriteFile(donePath, db, 0o644)
	for _, mv := range [][2]string{{"RenamedLater", "Renamed2"}, {"JunkRenamed", "Junk2"}} {
		if err := os.Rename(filepath.Join(root, A+mv[0]), filepath.Join(root, A+mv[1])); err != nil {
			t.Fatal(err)
		}
	}
	planner("catalog")
	spec := map[string]any{
		"id": "prune-e2e", "title": "Prune E2E", "root": "pool", "mount": root,
		"duplicatesDir": "users/ziggy/_duplicates",
		"batches": []any{map[string]any{"id": "empty", "title": "Emptied folders",
			"prune": map[string]any{"under": []string{"users/ziggy"}, "emptiedSince": before, "renamedBy": []string{donePath}}}},
	}
	specPath, planPath := filepath.Join(work, "spec.json"), filepath.Join(work, "plan.json")
	b, _ := json.Marshal(spec)
	_ = os.WriteFile(specPath, b, 0o644)
	planner("plan", specPath, "--out", planPath)
	planner("check", planPath, "--mount", root)

	raw, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Parse(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, bt := range plan.Batches {
		for _, op := range bt.Ops {
			if op.Kind != KindRmdir {
				t.Fatalf("op %s is %s", op.ID, op.Kind)
			}
			got = append(got, op.From)
		}
	}
	if want := []string{A + "Emptied/Sub", A + "Emptied", A + "Renamed2"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("prune listed %q, want %q (deepest first)", got, want)
	}
	side, err := os.ReadFile(filepath.Join(work, "plan-empty-left-alone.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{A + "JunkOnly", ".DS_Store", A + "HoldsKept", A + "Junk2"} {
		if !strings.Contains(string(side), w) {
			t.Errorf("left-alone list lacks %q:\n%s", w, side)
		}
	}
	for _, w := range []string{"AlwaysEmpty", "_duplicates/Old", "Lightroom/Old"} {
		if strings.Contains(string(side), w) || strings.Contains(string(raw), w) {
			t.Errorf("%q should be neither planned nor listed", w)
		}
	}

	layout := p.layout()
	s := p.service(t.TempDir())
	if _, _, err := s.Import(raw, "test"); err != nil {
		t.Fatalf("engine rejected the prune plan: %v\n%s", err, raw)
	}
	out, lines := collect()
	if err := s.Run(context.Background(), "prune-e2e", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("run: %v\n%s", err, strings.Join(*lines, "\n"))
	}
	if p.exists(0, A+"Emptied") || !p.exists(0, A+"AlwaysEmpty") || !p.exists(0, A+"JunkOnly/.DS_Store") || !p.exists(0, A+"HoldsKept/Never") {
		t.Fatalf("wrong folders removed:\n%s", strings.Join(p.layout(), "\n"))
	}
	if err := s.Undo(context.Background(), "prune-e2e", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("undo didn't restore:\n%s", strings.Join(got, "\n"))
	}
}

// The planning toolkit (tools/organise/planner.py) and this engine must
// agree on the plan format. This runs the real planner over a pool, then
// imports, runs and undoes its plan here.
func TestPlannerOutputRunsInEngine(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	script, _ := filepath.Abs("../../tools/organise/planner.py")
	if _, err := os.Stat(script); err != nil {
		t.Skip("planner.py not found")
	}

	p := newPool(t, 1)
	clip := make([]byte, 300_000)
	_, _ = rand.Read(clip)
	other := make([]byte, 300_000)
	_, _ = rand.Read(other)
	p.write(0, "users/ziggy/Media/2022/Videos/clip.mp4", string(clip))
	p.write(0, "users/ziggy/Media/2022/Mixed/clip.mp4", string(clip))
	p.write(0, "users/ziggy/Media/2022/Mixed/._clip.mp4", "sidecar")
	p.write(0, "users/ziggy/Media/2022/Videos/._clip.mp4", "sidecar")
	p.write(0, "users/ziggy/Media/2022/Mixed/lookalike.mp4", string(other)) // same size, other bytes
	p.write(0, "users/ziggy/Media/2022/Videos/lookalike.mp4", string(clip))
	p.write(0, "users/ziggy/Backups/Desktop PC (28-04-2024)/a.txt", "a")
	root := p.rc.Branches[0]
	layout, before := p.layout(), p.contents()

	work := t.TempDir()
	spec := map[string]any{
		"id": "planner-e2e", "title": "Planner E2E", "root": "pool", "mount": root,
		"duplicatesDir": "users/ziggy/_duplicates",
		"batches": []any{
			map[string]any{"id": "backups", "title": "Backups", "moves": []any{
				map[string]any{"from": "users/ziggy/Backups/Desktop PC (28-04-2024)", "to": "users/ziggy/Backups/Desktop PC/2024-04-28"},
			}},
			map[string]any{"id": "dups", "title": "Duplicates", "gather": map[string]any{
				"from": []string{"users/ziggy/Media/2022/Mixed"}, "keepers": []string{"users/ziggy/Media/2022/Videos"},
				"minSize": 1000,
			}},
		},
	}
	specPath := filepath.Join(work, "spec.json")
	b, _ := json.Marshal(spec)
	_ = os.WriteFile(specPath, b, 0o644)
	planPath := filepath.Join(work, "plan.json")
	for _, args := range [][]string{
		{"catalog"},
		{"hash", "--read-contents", "--min-size", "1000"},
		{"plan", specPath, "--out", planPath},
		{"check", planPath, "--mount", root},
	} {
		cmd := exec.Command(py, append([]string{script, "--work", work, "--root", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("planner %s: %v\n%s", args[0], err, out)
		}
	}
	data, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "lookalike") {
		t.Fatal("planner gathered a same-size file with different contents")
	}

	s := p.service(t.TempDir())
	if _, _, err := s.Import(data, "test"); err != nil {
		t.Fatalf("engine rejected the planner's plan: %v\n%s", err, data)
	}
	out, lines := collect()
	if err := s.Run(context.Background(), "planner-e2e", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("run: %v\n%s", err, strings.Join(*lines, "\n"))
	}
	if !p.exists(0, "users/ziggy/_duplicates/Media/2022/Mixed/clip.mp4") ||
		!p.exists(0, "users/ziggy/_duplicates/Media/2022/Mixed/._clip.mp4") ||
		!p.exists(0, "users/ziggy/Backups/Desktop PC/2024-04-28/a.txt") {
		t.Fatalf("plan didn't land:\n%s", strings.Join(p.layout(), "\n"))
	}
	sameContents(t, before, p.contents())
	if err := s.Undo(context.Background(), "planner-e2e", Selection{All: true}, "test", out); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := p.layout(); strings.Join(got, "\n") != strings.Join(layout, "\n") {
		t.Fatalf("undo didn't restore the pool:\n%s", strings.Join(got, "\n"))
	}
}
