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
