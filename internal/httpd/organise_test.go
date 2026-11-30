package httpd

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ziggybadans/control-panel/internal/organise"
)

// organiseServer is a test server with one plain-folder root holding a
// single loose file.
func organiseServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := testServer(t, "none")
	pool := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pool, "users/ziggy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pool, "users/ziggy/loose.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, err := organise.New(t.TempDir(), []organise.RootConfig{{
		Name: "pool", Path: pool, Protect: []string{"Plex"}, Pin: []string{"users", "users/ziggy"},
		Duplicates: "users/ziggy/_duplicates",
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	s.Organise = svc
	return s, pool
}

func loosePlan(t *testing.T, pool, to string) string {
	t.Helper()
	fi, err := os.Stat(filepath.Join(pool, "users/ziggy/loose.txt"))
	if err != nil {
		t.Fatal(err)
	}
	size, mt := fi.Size(), fi.ModTime().UnixNano()
	p := organise.Plan{
		Format: organise.Format, Version: organise.Version, ID: "http-plan", Title: "HTTP", Root: "pool",
		Batches: []organise.Batch{{ID: "b", Title: "B", Ops: []organise.Op{{
			ID: "loose", Kind: organise.KindMove, From: "users/ziggy/loose.txt", To: to,
			Expect: organise.Expect{Type: "file", Size: &size, MtimeNs: &mt},
		}}}},
	}
	b, _ := json.Marshal(p)
	return string(b)
}

func TestOrganiseEndpointsRequireConfirm(t *testing.T) {
	s, _ := organiseServer(t)
	h := s.Handler()
	hdr := map[string]string{"X-CP": "1"}
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/organise/plans/p1/run", `{"all":true}`},
		{"POST", "/api/organise/plans/p1/undo", `{"all":true}`},
		{"DELETE", "/api/organise/plans/p1", `{}`},
		{"POST", "/api/organise/plans/p1/op/recover", `{"op":"o1"}`},
		{"POST", "/api/organise/plans/p1/op/resolve", `{"op":"o1"}`},
	} {
		if rec := doBody(h, c.method, c.path, c.body, hdr); rec.Code != http.StatusPreconditionRequired {
			t.Errorf("%s %s without confirm: got %d, want 428", c.method, c.path, rec.Code)
		}
	}
}

func TestOrganiseImportRunUndoOverHTTP(t *testing.T) {
	s, pool := organiseServer(t)
	h := s.Handler()
	hdr := map[string]string{"X-CP": "1"}

	// A plan that moves something out of a protected tree is refused, with
	// its problems listed.
	bad := strings.Replace(loosePlan(t, pool, "Plex/loose.txt"), `"http-plan"`, `"bad-plan"`, 1)
	rec := doBody(h, "POST", "/api/organise/plans", bad, hdr)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "protected") {
		t.Fatalf("protected destination: got %d %s, want 422 mentioning protected", rec.Code, rec.Body.String())
	}

	rec = doBody(h, "POST", "/api/organise/plans", loosePlan(t, pool, "users/ziggy/Inbox/loose.txt"), hdr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("import: got %d %s", rec.Code, rec.Body.String())
	}
	// Same id again: refused.
	rec = doBody(h, "POST", "/api/organise/plans", loosePlan(t, pool, "users/ziggy/Inbox/loose.txt"), hdr)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate import: got %d", rec.Code)
	}

	run := func(verb string) {
		t.Helper()
		rec := doBody(h, "POST", "/api/organise/plans/http-plan/"+verb, `{"all":true}`,
			map[string]string{"X-CP": "1", "X-Confirm": "http-plan"})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s: got %d %s", verb, rec.Code, rec.Body.String())
		}
		deadline := time.Now().Add(5 * time.Second)
		for s.OrgJobs.Current() != nil && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	state := func() string {
		t.Helper()
		rec := do(h, "GET", "/api/organise/plans/http-plan/ops", nil)
		var page organise.OpsPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Ops) != 1 {
			t.Fatalf("ops: %d %s", rec.Code, rec.Body.String())
		}
		return string(page.Ops[0].State)
	}

	run("run")
	if got := state(); got != "done" {
		t.Fatalf("after run: %s", got)
	}
	if _, err := os.Stat(filepath.Join(pool, "users/ziggy/Inbox/loose.txt")); err != nil {
		t.Fatal("file didn't move")
	}
	// The job shows up in the shared job list.
	rec = do(h, "GET", "/api/jobs", nil)
	if !strings.Contains(rec.Body.String(), "organise.run") {
		t.Fatalf("organise job missing from /api/jobs: %s", rec.Body.String())
	}
	// Deleting a plan with a done op is refused.
	rec = doBody(h, "DELETE", "/api/organise/plans/http-plan", `{}`, map[string]string{"X-CP": "1", "X-Confirm": "http-plan"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("delete with a done op: got %d", rec.Code)
	}
	run("undo")
	if got := state(); got != "undone" {
		t.Fatalf("after undo: %s", got)
	}
	if _, err := os.Stat(filepath.Join(pool, "users/ziggy/loose.txt")); err != nil {
		t.Fatal("undo didn't move the file back")
	}
	// Everything was audited.
	rec = do(h, "GET", "/api/audit", nil)
	for _, action := range []string{"organise.import", "organise.run", "organise.undo", "organise.delete"} {
		if !strings.Contains(rec.Body.String(), action) {
			t.Errorf("audit log has no %s entry", action)
		}
	}
}
