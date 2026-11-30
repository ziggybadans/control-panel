package httpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/ziggybadans/control-panel/internal/jobs"
	"github.com/ziggybadans/control-panel/internal/organise"
)

// The Organise page runs reviewed plans of moves over the storage pool.
// Every mutating endpoint is audited; runs, undos and deletes require the
// plan id in X-Confirm, and recovery/resolve require the op id. Jobs run
// on their own runner (long verifications must not block Minecraft
// backups) but never alongside a snapraid job.

func (s *Server) organiseReady(w http.ResponseWriter) bool {
	if s.Organise == nil || !s.Organise.Configured() {
		writeErr(w, http.StatusNotFound, "no organise roots configured (organise.roots in config.yaml)")
		return false
	}
	return true
}

// GET /api/organise?archived=1
func (s *Server) handleOrganise(w http.ResponseWriter, r *http.Request) {
	if s.Organise == nil || !s.Organise.Configured() {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "roots": []any{}, "plans": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured": true,
		"roots":      s.Organise.Roots(),
		"plans":      s.Organise.Plans(r.URL.Query().Get("archived") == "1"),
	})
}

// POST /api/organise/plans — the body is the plan file itself.
func (s *Server) handleOrganiseImport(w http.ResponseWriter, r *http.Request) {
	if !s.organiseReady(w) {
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, organise.MaxPlanBytes))
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "plan too large or unreadable: %s", err)
		return
	}
	sum, warnings, err := s.Organise.Import(data, s.clientIP(r))
	_ = s.record(r, "organise.import", sum.ID, fmt.Sprintf("%d ops", sum.Ops), err)
	if err != nil {
		var ve *organise.ValidationError
		if errors.As(err, &ve) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error": err.Error(), "problems": ve.Problems, "warnings": warnings,
			})
			return
		}
		writeErr(w, http.StatusUnprocessableEntity, "%s", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"plan": sum, "warnings": warnings})
}

// GET /api/organise/plans/{id}
func (s *Server) handleOrganisePlan(w http.ResponseWriter, r *http.Request) {
	if !s.organiseReady(w) {
		return
	}
	d, err := s.Organise.Plan(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "%s", err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// GET /api/organise/plans/{id}/ops?batch=&state=&q=&offset=&limit=
func (s *Server) handleOrganiseOps(w http.ResponseWriter, r *http.Request) {
	if !s.organiseReady(w) {
		return
	}
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	page, err := s.Organise.Ops(r.PathValue("id"), organise.OpFilter{
		Batch: q.Get("batch"), State: q.Get("state"), Query: q.Get("q"),
		Offset: max(offset, 0), Limit: limit,
	})
	if err != nil {
		writeErr(w, http.StatusNotFound, "%s", err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// GET /api/organise/plans/{id}/journal?offset=&limit=
func (s *Server) handleOrganiseJournal(w http.ResponseWriter, r *http.Request) {
	if !s.organiseReady(w) {
		return
	}
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	recs, total, err := s.Organise.Journal(r.PathValue("id"), max(offset, 0), limit)
	if err != nil {
		writeErr(w, http.StatusNotFound, "%s", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": recs, "total": total})
}

func describeSelection(sel organise.Selection) string {
	var parts []string
	if sel.All {
		parts = append(parts, "all")
	}
	if len(sel.Batches) > 0 {
		parts = append(parts, "batches "+strings.Join(sel.Batches, ","))
	}
	switch n := len(sel.Ops); {
	case n > 0 && n <= 5:
		parts = append(parts, "ops "+strings.Join(sel.Ops, ","))
	case n > 5:
		parts = append(parts, fmt.Sprintf("%d ops", n))
	}
	return strings.Join(parts, "; ")
}

// startOrganiseJob runs fn on the organise runner unless snapraid is busy:
// a parity sync must never read the pool while files move under it. The
// plan is reserved before the job is accepted, so it can't be deleted or
// resolved in the moment before the job starts.
func (s *Server) startOrganiseJob(kind, plan string, fn func(ctx context.Context, out func(string)) error) (*jobs.View, error) {
	if cur := s.Jobs.Current(); cur != nil && strings.HasPrefix(cur.Kind, "snapraid.") {
		return nil, fmt.Errorf("%s is running; wait for it to finish", cur.Kind)
	}
	release, err := s.Organise.Reserve(plan)
	if err != nil {
		return nil, err
	}
	job, err := s.OrgJobs.Start(kind, plan, func(ctx context.Context, out func(string)) error {
		defer release()
		return fn(ctx, out)
	})
	if err != nil {
		release()
		return nil, err
	}
	return job, nil
}

// POST /api/organise/plans/{id}/{verb}  verb: check | run | undo
func (s *Server) handleOrganiseJob(w http.ResponseWriter, r *http.Request) {
	if !s.organiseReady(w) {
		return
	}
	id, verb := r.PathValue("id"), r.PathValue("verb")
	var sel organise.Selection
	if !readJSON(w, r, &sel, 4<<20) {
		return
	}
	by := s.clientIP(r)
	var fn func(ctx context.Context, out func(string)) error
	switch verb {
	case "check":
		fn = func(ctx context.Context, out func(string)) error { return s.Organise.Check(ctx, id, sel, out) }
	case "run":
		if !requireConfirm(w, r, id) {
			return
		}
		fn = func(ctx context.Context, out func(string)) error { return s.Organise.Run(ctx, id, sel, by, out) }
	case "undo":
		if !requireConfirm(w, r, id) {
			return
		}
		fn = func(ctx context.Context, out func(string)) error { return s.Organise.Undo(ctx, id, sel, by, out) }
	default:
		writeErr(w, http.StatusBadRequest, "invalid action %q", verb)
		return
	}
	job, err := s.startOrganiseJob("organise."+verb, id, fn)
	if verb != "check" {
		_ = s.record(r, "organise."+verb, id, describeSelection(sel), err)
	}
	if err != nil {
		writeErr(w, http.StatusConflict, "%s", err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

// POST /api/organise/plans/{id}/recover {op}   X-Confirm: op id
// POST /api/organise/plans/{id}/resolve {op}   X-Confirm: op id
func (s *Server) handleOrganiseOpAction(w http.ResponseWriter, r *http.Request) {
	if !s.organiseReady(w) {
		return
	}
	id, verb := r.PathValue("id"), r.PathValue("verb")
	var body struct {
		Op string `json:"op"`
	}
	if !readJSON(w, r, &body, 16*1024) {
		return
	}
	if body.Op == "" {
		writeErr(w, http.StatusBadRequest, "op is required")
		return
	}
	if !requireConfirm(w, r, body.Op) {
		return
	}
	by := s.clientIP(r)
	target := id + ":" + body.Op
	switch verb {
	case "recover":
		job, err := s.startOrganiseJob("organise.recover", id, func(ctx context.Context, out func(string)) error {
			return s.Organise.Recover(ctx, id, body.Op, by, out)
		})
		_ = s.record(r, "organise.recover", target, "", err)
		if err != nil {
			writeErr(w, http.StatusConflict, "%s", err)
			return
		}
		writeJSON(w, http.StatusAccepted, job)
	case "resolve":
		if cur := s.OrgJobs.Current(); cur != nil && cur.Target == id {
			writeErr(w, http.StatusConflict, "the plan is running")
			return
		}
		err := s.Organise.Resolve(id, body.Op, by)
		s.actionResult(w, r, "organise.resolve", target, "marked resolved by hand", err)
	default:
		writeErr(w, http.StatusBadRequest, "invalid action %q", verb)
	}
}

// POST /api/organise/plans/{id}/archive {archived}
func (s *Server) handleOrganiseArchive(w http.ResponseWriter, r *http.Request) {
	if !s.organiseReady(w) {
		return
	}
	var body struct {
		Archived bool `json:"archived"`
	}
	if !readJSON(w, r, &body, 1024) {
		return
	}
	id := r.PathValue("id")
	err := s.Organise.SetArchived(id, body.Archived)
	s.actionResult(w, r, "organise.archive", id, strconv.FormatBool(body.Archived), err)
}

// DELETE /api/organise/plans/{id}   X-Confirm: plan id
func (s *Server) handleOrganiseDelete(w http.ResponseWriter, r *http.Request) {
	if !s.organiseReady(w) {
		return
	}
	id := r.PathValue("id")
	if !requireConfirm(w, r, id) {
		return
	}
	if cur := s.OrgJobs.Current(); cur != nil && cur.Target == id {
		writeErr(w, http.StatusConflict, "the plan is running")
		return
	}
	err := s.Organise.Delete(id)
	s.actionResult(w, r, "organise.delete", id, "", err)
}

// --- jobs from both runners ---------------------------------------------------

// allJobs merges the general and organise job lists, running first, then
// newest.
func (s *Server) allJobs() []jobs.View {
	list := s.Jobs.List()
	if s.OrgJobs != nil {
		list = append(list, s.OrgJobs.List()...)
	}
	sort.SliceStable(list, func(i, j int) bool {
		ri, rj := list[i].State == jobs.StateRunning, list[j].State == jobs.StateRunning
		if ri != rj {
			return ri
		}
		return list[i].StartedAt > list[j].StartedAt
	})
	return list
}
