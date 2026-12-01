package organise

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const didExisted = "existed"

// planState is an imported plan plus everything known about its ops.
type planState struct {
	plan       *Plan
	id         string
	dir        string
	journal    *Journal
	ops        map[string]*opState
	refs       map[string]opRef
	order      []string // op ids in plan order
	open       map[string]*runRec
	warnings   []string
	importedAt int64
	importedBy string
	archived   bool
	current    string // op in progress
	busy       bool   // a job for this plan is accepted or running
	problem    string // the plan can't be loaded: nothing runs
	// blocked is set when the plan no longer passes the root's rules.
	// Run and Check refuse; Undo and Recover still work, since they only
	// put things back where they were.
	blocked string
}

type opRef struct {
	batch int
	op    *Op
}

func newPlanState(p *Plan, dir string) *planState {
	ps := &planState{
		plan: p, id: p.ID, dir: dir,
		ops:  map[string]*opState{},
		refs: map[string]opRef{},
		open: map[string]*runRec{},
	}
	for bi := range p.Batches {
		for oi := range p.Batches[bi].Ops {
			op := &p.Batches[bi].Ops[oi]
			ps.ops[op.ID] = &opState{State: StatePending}
			ps.refs[op.ID] = opRef{batch: bi, op: op}
			ps.order = append(ps.order, op.ID)
		}
	}
	return ps
}

// Service holds every imported plan and runs their ops. Runs are
// serialised by the caller's job runner; the mutex guards state shared
// with API readers.
type Service struct {
	mu    sync.Mutex
	dir   string
	roots []RootConfig
	plans map[string]*planState
	// Notify, when set, is called (without locks held) after op states
	// change, so the UI can refresh.
	Notify func(planID string)
}

// New loads every plan under dataDir/organise.
func New(dataDir string, roots []RootConfig) (*Service, error) {
	s := &Service{
		dir:   filepath.Join(dataDir, "organise"),
		roots: roots,
		plans: map[string]*planState{},
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		s.plans[e.Name()] = s.load(filepath.Join(s.dir, e.Name()), e.Name())
	}
	return s, nil
}

func (s *Service) load(dir, name string) *planState {
	broken := func(err error) *planState {
		return &planState{id: name, dir: dir, problem: err.Error(),
			ops: map[string]*opState{}, refs: map[string]opRef{}, open: map[string]*runRec{}}
	}
	f, err := os.Open(filepath.Join(dir, "plan.json"))
	if err != nil {
		return broken(err)
	}
	p, err := Parse(f)
	f.Close()
	if err != nil {
		return broken(err)
	}
	var rules *Rules
	if rc, ok := s.rootConfig(p.Root); ok {
		rules = rc.rules()
	}
	warnings, verr := p.Validate(rules)
	ps := newPlanState(p, dir)
	ps.warnings = warnings
	if verr != nil {
		ps.blocked = "the plan no longer passes the root's rules: " + verr.Error()
	}
	j, recs, err := openJournal(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		// Without the journal nothing is known about what ran: show that,
		// rather than every op as pending.
		ps.problem = err.Error()
		for _, st := range ps.ops {
			st.State = StateUnknown
		}
		return ps
	}
	ps.journal = j
	for _, r := range recs {
		ps.feed(r)
	}
	// Runs that never ended were interrupted: record that durably, so the
	// journal itself says which run needs recovering.
	for _, r := range ps.interrupted() {
		rec, err := j.append(r, true)
		if err != nil {
			rec = r
		}
		ps.feed(rec)
	}
	if _, err := os.Stat(filepath.Join(dir, "archived")); err == nil {
		ps.archived = true
	}
	return ps
}

// Close closes every journal.
func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ps := range s.plans {
		if ps.journal != nil {
			_ = ps.journal.close()
		}
	}
}

// Configured reports whether any root is configured.
func (s *Service) Configured() bool { return len(s.roots) > 0 }

func (s *Service) rootConfig(name string) (RootConfig, bool) {
	for _, r := range s.roots {
		if r.Name == name {
			return r, true
		}
	}
	return RootConfig{}, false
}

// Roots inspects every configured root.
func (s *Service) Roots() []Root {
	out := make([]Root, 0, len(s.roots))
	for _, rc := range s.roots {
		out = append(out, inspectRoot(rc))
	}
	return out
}

func (s *Service) notify(id string) {
	if s.Notify != nil {
		s.Notify(id)
	}
}

// log appends r to the plan's journal and applies it to the in-memory
// state. The state is updated even if the write fails, so the UI shows
// what really happened; the error goes back to the caller, which never
// acts on a step whose "do" record didn't reach the disk.
func (s *Service) log(ps *planState, r Record, durable bool) error {
	rec, err := ps.journal.append(r, durable)
	s.mu.Lock()
	ps.feed(rec)
	s.mu.Unlock()
	return err
}

// --- import / delete / archive -------------------------------------------

// Import validates a plan file and stores it. Nothing on disk changes.
func (s *Service) Import(data []byte, by string) (PlanSummary, []string, error) {
	if len(data) > MaxPlanBytes {
		return PlanSummary{}, nil, fmt.Errorf("plan is larger than %d MiB", MaxPlanBytes>>20)
	}
	p, err := Parse(bytes.NewReader(data))
	if err != nil {
		return PlanSummary{}, nil, err
	}
	rc, ok := s.rootConfig(p.Root)
	if !ok {
		return PlanSummary{}, nil, fmt.Errorf("the plan is for root %q, which isn't configured (organise.roots in config.yaml)", p.Root)
	}
	warnings, err := p.Validate(rc.rules())
	if err != nil {
		return PlanSummary{}, warnings, err
	}

	s.mu.Lock()
	_, exists := s.plans[p.ID]
	s.mu.Unlock()
	dir := filepath.Join(s.dir, p.ID)
	if _, err := os.Stat(dir); exists || err == nil {
		return PlanSummary{}, nil, fmt.Errorf("a plan with id %q already exists; give the new one another id", p.ID)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return PlanSummary{}, nil, err
	}
	// Keep the exact bytes that were reviewed.
	if err := writeDurable(filepath.Join(dir, "plan.json"), data); err != nil {
		return PlanSummary{}, nil, err
	}
	j, _, err := openJournal(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		return PlanSummary{}, nil, err
	}
	ps := newPlanState(p, dir)
	ps.warnings = warnings
	ps.journal = j
	sum := sha256.Sum256(data)
	if err := s.log(ps, Record{Type: recImport, By: by, Msg: "sha256 " + hex.EncodeToString(sum[:])}, true); err != nil {
		return PlanSummary{}, nil, err
	}
	s.mu.Lock()
	s.plans[p.ID] = ps
	out := ps.summary()
	s.mu.Unlock()
	s.notify(p.ID)
	return out, warnings, nil
}

// Delete removes a plan from the list. Its folder (plan and journal) is
// kept under organise/.trash. Refused while any op is done or needs
// attention: there would be moves left to undo.
func (s *Service) Delete(id string) error {
	s.mu.Lock()
	ps, ok := s.plans[id]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown plan %q", id)
	}
	if ps.current != "" || ps.busy {
		s.mu.Unlock()
		return errors.New("the plan is running")
	}
	if ps.problem != "" {
		s.mu.Unlock()
		return errors.New("the plan's records can't be read, so it can't be deleted from the panel: " + ps.problem)
	}
	for _, st := range ps.ops {
		if st.State == StateDone || st.State == StateAttention {
			s.mu.Unlock()
			return errors.New("some ops are done or need attention; undo or recover them first, or archive the plan instead")
		}
	}
	delete(s.plans, id)
	s.mu.Unlock()

	if ps.journal != nil {
		_ = ps.journal.close()
	}
	trash := filepath.Join(s.dir, ".trash")
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(trash, fmt.Sprintf("%s-%d", id, time.Now().Unix()))
	if err := renameNoReplace(ps.dir, dst); err != nil {
		return err
	}
	s.notify(id)
	return nil
}

// SetArchived hides (or shows) a plan in the default list.
func (s *Service) SetArchived(id string, archived bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, ok := s.plans[id]
	if !ok {
		return fmt.Errorf("unknown plan %q", id)
	}
	marker := filepath.Join(ps.dir, "archived")
	if archived {
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			return err
		}
	} else if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		return err
	}
	ps.archived = archived
	return nil
}

// --- selection --------------------------------------------------------------

// Selection picks ops: all of them, whole batches, and/or single ops.
type Selection struct {
	All     bool     `json:"all,omitempty"`
	Batches []string `json:"batches,omitempty"`
	Ops     []string `json:"ops,omitempty"`
}

func (ps *planState) resolve(sel Selection) ([]opRef, error) {
	want := map[string]bool{}
	if sel.All {
		for _, id := range ps.order {
			want[id] = true
		}
	}
	for _, b := range sel.Batches {
		found := false
		for bi := range ps.plan.Batches {
			if ps.plan.Batches[bi].ID == b {
				found = true
				for oi := range ps.plan.Batches[bi].Ops {
					want[ps.plan.Batches[bi].Ops[oi].ID] = true
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("unknown batch %q", b)
		}
	}
	for _, o := range sel.Ops {
		if _, ok := ps.refs[o]; !ok {
			return nil, fmt.Errorf("unknown op %q", o)
		}
		want[o] = true
	}
	if len(want) == 0 {
		return nil, errors.New("nothing selected")
	}
	out := make([]opRef, 0, len(want))
	for _, id := range ps.order {
		if want[id] {
			out = append(out, ps.refs[id])
		}
	}
	return out, nil
}

// prepare looks up a plan and its root for a job.
func (s *Service) prepare(id string) (*planState, *engine, error) {
	s.mu.Lock()
	ps, ok := s.plans[id]
	s.mu.Unlock()
	if !ok {
		return nil, nil, fmt.Errorf("unknown plan %q", id)
	}
	if ps.problem != "" {
		return nil, nil, errors.New(ps.problem)
	}
	rc, ok := s.rootConfig(ps.plan.Root)
	if !ok {
		return nil, nil, fmt.Errorf("root %q is no longer configured", ps.plan.Root)
	}
	eng, err := s.engineFor(ps, rc)
	if err != nil {
		return nil, nil, err
	}
	return ps, eng, nil
}

// engineFor inspects the root now. Called before every op: a drive that
// drops out mid-run stops the run at the next op.
func (s *Service) engineFor(ps *planState, rc RootConfig) (*engine, error) {
	root := inspectRoot(rc)
	if root.Problem != "" {
		return nil, fmt.Errorf("root %s: %s", root.Name, root.Problem)
	}
	// Only the root's configured folder counts: a plan can't choose its own.
	return &engine{root: &root, dupDir: root.Duplicates}, nil
}

// Reserve marks a plan busy for a job about to start, so it can't be
// deleted or resolved in the gap before the job runs. Call release when
// the job ends (or fails to start).
func (s *Service) Reserve(id string) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, ok := s.plans[id]
	if !ok {
		return nil, fmt.Errorf("unknown plan %q", id)
	}
	if ps.busy {
		return nil, errors.New("the plan is already running")
	}
	ps.busy = true
	return func() {
		s.mu.Lock()
		ps.busy = false
		s.mu.Unlock()
	}, nil
}

func (s *Service) stateOf(ps *planState, op string) OpState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ps.ops[op].State
}

func (s *Service) setCurrent(ps *planState, op string) {
	s.mu.Lock()
	ps.current = op
	s.mu.Unlock()
}

func newRunID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// --- running ----------------------------------------------------------------

// stepper journals and applies steps for one run.
type stepper struct {
	s   *Service
	ps  *planState
	eng *engine
	op  string
	run string
	n   int
	out func(string)
	inv involvement
}

// do journals a step durably, then performs it.
func (t *stepper) do(st *Step, undo bool) (happened bool, err error) {
	t.n++
	n := t.n
	if err := t.s.log(t.ps, Record{Type: recDo, Op: t.op, Run: t.run, N: n, Step: st, Undo: undo}, true); err != nil {
		return false, fmt.Errorf("journal unavailable, so nothing was done: %w", err)
	}
	happened, err = t.eng.apply(st, t.inv)
	switch {
	case errors.Is(err, errExisted):
		_ = t.s.log(t.ps, Record{Type: recDid, Op: t.op, Run: t.run, N: n, Msg: didExisted}, false)
		return false, nil
	case errors.Is(err, errNotEmpty), errors.Is(err, errNotOurs):
		_ = t.s.log(t.ps, Record{Type: recDid, Op: t.op, Run: t.run, N: n, Msg: "left in place: " + err.Error()}, false)
		t.out(fmt.Sprintf("    left %s in place: %s", st.Path, err))
		return false, nil
	case err != nil:
		_ = t.s.log(t.ps, Record{Type: recFail, Op: t.op, Run: t.run, N: n, Step: st, Msg: err.Error()}, false)
		return happened, err
	}
	// The step happened. If that can't be recorded, stop here: what
	// follows is reversed, and recovery would judge from the disk anyway.
	if err := t.s.log(t.ps, Record{Type: recDid, Op: t.op, Run: t.run, N: n, Step: st}, false); err != nil {
		return true, fmt.Errorf("journal unavailable after a step: %w", err)
	}
	return true, nil
}

// applyAll performs steps in order. On a failure it reverses the steps
// that happened, newest first.
func (t *stepper) applyAll(steps []Step) (applied []Step, failErr, rollbackErr error) {
	if t.inv == nil {
		t.inv = involve(steps)
	}
	for i := range steps {
		st := steps[i]
		happened, err := t.do(&st, false)
		if happened {
			applied = append(applied, st)
		}
		if err != nil {
			return nil, err, t.reverse(applied)
		}
	}
	return applied, nil, nil
}

func (t *stepper) reverse(applied []Step) error {
	for i := len(applied) - 1; i >= 0; i-- {
		inv := applied[i].inverse()
		if _, err := t.do(&inv, true); err != nil {
			return fmt.Errorf("couldn't reverse %s: %w", applied[i], err)
		}
	}
	return nil
}

func (s *Service) begin(ps *planState, eng *engine, op, mode string, prev OpState, steps []Step, by string, out func(string)) *stepper {
	t := &stepper{s: s, ps: ps, eng: eng, op: op, run: newRunID(), out: out}
	_ = s.log(ps, Record{Type: recBegin, Op: op, Run: t.run, Mode: mode, Prev: prev, Steps: steps, By: by}, false)
	return t
}

func (t *stepper) end(state OpState, msg string) {
	if err := t.s.log(t.ps, Record{Type: recEnd, Op: t.op, Run: t.run, State: state, Msg: msg}, true); err != nil {
		t.out("    warning: couldn't record the outcome: " + err.Error())
	}
}

func (s *Service) refuse(ps *planState, op, mode, msg, by string) {
	_ = s.log(ps, Record{Type: recRefused, Op: op, Mode: mode, Msg: msg, By: by}, false)
}

// progressPrinter reports long verifications every 10 seconds.
func progressPrinter(out func(string)) func(done, total int64) {
	last := time.Now()
	return func(done, total int64) {
		if time.Since(last) < 10*time.Second || total == 0 {
			return
		}
		last = time.Now()
		out(fmt.Sprintf("    verifying against keeper: %d%% of %s", done*100/total, fmtBytes(total)))
	}
}

// runOne runs a single op. stop means the run should end here with
// nothing changed for this op: the job was cancelled (msg empty) or the
// drives no longer pass their checks (msg says why).
func (s *Service) runOne(ctx context.Context, ps *planState, eng *engine, rc RootConfig, op *Op, by string, out func(string)) (state OpState, msg string, stop bool) {
	prev := s.stateOf(ps, op.ID)
	pl, err := eng.plan(ctx, op, true, progressPrinter(out))
	if err != nil {
		if ctx.Err() != nil {
			return prev, "", true
		}
		s.refuse(ps, op.ID, modeRun, err.Error(), by)
		return StateFailed, err.Error(), false
	}
	// Comparing a big file can take a long time: check the drives again
	// right before anything moves.
	if eng, err = s.engineFor(ps, rc); err != nil {
		return prev, err.Error(), true
	}
	t := s.begin(ps, eng, op.ID, modeRun, prev, pl.steps, by, out)
	applied, ferr, rberr := t.applyAll(pl.steps)
	if ferr == nil {
		perr := eng.verifyPost(op, applied)
		if perr == nil {
			perr = eng.verifyGather(op, pl)
		}
		if perr != nil {
			ferr, rberr = perr, t.reverse(applied)
		}
	}
	switch {
	case ferr == nil && op.Kind == KindRmdir:
		state, msg = StateDone, fmt.Sprintf("removed the empty folder (%s)", plural(pl.drives, "drive"))
	case ferr == nil:
		state, msg = StateDone, fmt.Sprintf("moved (%s)", plural(pl.drives, "drive"))
	case rberr == nil:
		state, msg = StateFailed, ferr.Error()+". Everything was put back."
	default:
		state, msg = StateAttention, ferr.Error()+". Putting it back failed too: "+rberr.Error()
	}
	t.end(state, msg)
	return state, msg, false
}

// Run runs the selected ops in plan order. Done ops are skipped, and so
// are ops needing attention. It stops at the first op that needs attention.
func (s *Service) Run(ctx context.Context, id string, sel Selection, by string, out func(string)) error {
	ps, eng, err := s.prepare(id)
	if err != nil {
		return err
	}
	if ps.blocked != "" {
		return errors.New(ps.blocked)
	}
	refs, err := ps.resolve(sel)
	if err != nil {
		return err
	}
	rc, _ := s.rootConfig(ps.plan.Root)
	var done, failed, skipped int
	defer s.setCurrent(ps, "")
	for i, ref := range refs {
		if ctx.Err() != nil {
			out("Stopped by request.")
			break
		}
		switch s.stateOf(ps, ref.op.ID) {
		case StateDone, StateAttention:
			skipped++
			continue
		}
		if i > 0 {
			if eng, err = s.engineFor(ps, rc); err != nil {
				out("Stopping: " + err.Error())
				return err
			}
		}
		s.setCurrent(ps, ref.op.ID)
		if ref.op.Kind == KindRmdir {
			out(fmt.Sprintf("[%d/%d] %s  remove empty folder %s", i+1, len(refs), ref.op.ID, ref.op.From))
		} else {
			out(fmt.Sprintf("[%d/%d] %s  %s -> %s", i+1, len(refs), ref.op.ID, ref.op.From, ref.op.To))
		}
		state, msg, stop := s.runOne(ctx, ps, eng, rc, ref.op, by, out)
		s.setCurrent(ps, "")
		s.notify(id)
		if stop {
			if msg == "" {
				out("  stopped by request before this op changed anything")
				break
			}
			out("Stopping before this op: " + msg)
			return errors.New(msg)
		}
		if err := ps.journal.err(); err != nil {
			out("Stopping: the journal can't be written (" + err.Error() + ")")
			return fmt.Errorf("journal unavailable: %w", err)
		}
		out("  " + string(state) + ": " + msg)
		switch state {
		case StateDone:
			done++
		case StateFailed:
			failed++
		case StateAttention:
			out("Stopping: this op needs attention before anything else runs.")
			return fmt.Errorf("op %s needs attention: %s", ref.op.ID, msg)
		}
	}
	out(fmt.Sprintf("Finished: %d done, %d refused or failed, %d skipped (already done or needing attention).", done, failed, skipped))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if failed > 0 {
		return fmt.Errorf("%s refused or failed; nothing changed for those", plural(failed, "op"))
	}
	return nil
}

// undoOne reverses a done op, after checking every step can be reversed.
func (s *Service) undoOne(ps *planState, eng *engine, op *Op, by string, out func(string)) (OpState, string) {
	s.mu.Lock()
	done := append([]Step(nil), ps.ops[op.ID].done...)
	s.mu.Unlock()
	if len(done) == 0 {
		msg := "there's no record of how this op was done, so it can't be undone here"
		s.refuse(ps, op.ID, modeUndo, msg, by)
		return StateDone, msg
	}
	inverses := make([]Step, 0, len(done))
	for i := len(done) - 1; i >= 0; i-- {
		inverses = append(inverses, done[i].inverse())
	}
	for i, inv := range inverses {
		if inv.Action == actMkdir && op.Kind == KindRmdir {
			// Recreating a removed folder needs its parent: undo the op that
			// removed the parent first (Undo all does, last op first).
			if p := parentOf(inv.Path); p != "" {
				bi := eng.branchIndex(inv.Branch)
				if bi < 0 {
					return s.undoRefused(ps, op, fmt.Sprintf("branch %s is no longer part of the pool", inv.Branch), by)
				}
				if n, ok, err := eng.lstat(bi, p); err != nil {
					return s.undoRefused(ps, op, err.Error(), by)
				} else if !ok || n.Type != "dir" {
					return s.undoRefused(ps, op, fmt.Sprintf("its parent folder %s isn't on %s; undo the op that removed it first", p, inv.Branch), by)
				}
			}
			continue
		}
		if inv.Action != actRename {
			continue
		}
		fwd := done[len(done)-1-i]
		bi := eng.branchIndex(inv.Branch)
		if bi < 0 {
			return s.undoRefused(ps, op, fmt.Sprintf("branch %s is no longer part of the pool", inv.Branch), by)
		}
		cur, ok, err := eng.lstat(bi, inv.From)
		if err != nil {
			return s.undoRefused(ps, op, err.Error(), by)
		}
		if !ok {
			return s.undoRefused(ps, op, fmt.Sprintf("%s isn't on %s any more", inv.From, inv.Branch), by)
		}
		// A rename keeps the inode: anything else there now isn't what
		// this op moved, however similar it looks.
		if fwd.Ino != 0 && cur.Ino != fwd.Ino {
			return s.undoRefused(ps, op, fmt.Sprintf("what's at %s on %s now isn't what this op moved there", inv.From, inv.Branch), by)
		}
		if p := fwd.Post; p != nil {
			if cur.Type != p.Type || (p.Type == "file" && (cur.Size != p.Size || cur.MtimeNs != p.MtimeNs)) {
				return s.undoRefused(ps, op, fmt.Sprintf("%s changed after it was moved", inv.From), by)
			}
		}
		if where, err := eng.existsAnywhere(inv.To); err != nil {
			return s.undoRefused(ps, op, err.Error(), by)
		} else if where != "" {
			return s.undoRefused(ps, op, fmt.Sprintf("%s is taken again (on %s)", inv.To, where), by)
		}
	}
	t := s.begin(ps, eng, op.ID, modeUndo, StateDone, inverses, by, out)
	_, ferr, rberr := t.applyAll(inverses)
	var state OpState
	var msg string
	switch {
	case ferr == nil && op.Kind == KindRmdir:
		state, msg = StateUndone, "recreated the folder"
	case ferr == nil:
		state, msg = StateUndone, "moved back"
	case rberr == nil:
		state, msg = StateDone, "undo failed: "+ferr.Error()+". It's left as it was (done)."
	default:
		state, msg = StateAttention, "undo failed: "+ferr.Error()+". Restoring it failed too: "+rberr.Error()
	}
	t.end(state, msg)
	return state, msg
}

func (s *Service) undoRefused(ps *planState, op *Op, msg, by string) (OpState, string) {
	msg = "can't undo: " + msg
	s.refuse(ps, op.ID, modeUndo, msg, by)
	return StateDone, msg
}

// Undo reverses the selected done ops, last first.
func (s *Service) Undo(ctx context.Context, id string, sel Selection, by string, out func(string)) error {
	ps, _, err := s.prepare(id)
	if err != nil {
		return err
	}
	refs, err := ps.resolve(sel)
	if err != nil {
		return err
	}
	rc, _ := s.rootConfig(ps.plan.Root)
	defer s.setCurrent(ps, "")
	var undone, failed int
	for i := len(refs) - 1; i >= 0; i-- {
		ref := refs[i]
		if ctx.Err() != nil {
			out("Stopped by request.")
			break
		}
		if s.stateOf(ps, ref.op.ID) != StateDone {
			continue
		}
		eng, err := s.engineFor(ps, rc)
		if err != nil {
			out("Stopping: " + err.Error())
			return err
		}
		s.setCurrent(ps, ref.op.ID)
		out(fmt.Sprintf("undo %s  %s -> %s", ref.op.ID, ref.op.To, ref.op.From))
		state, msg := s.undoOne(ps, eng, ref.op, by, out)
		s.setCurrent(ps, "")
		s.notify(id)
		out("  " + string(state) + ": " + msg)
		if err := ps.journal.err(); err != nil {
			return fmt.Errorf("journal unavailable: %w", err)
		}
		switch state {
		case StateUndone:
			undone++
		case StateAttention:
			return fmt.Errorf("op %s needs attention: %s", ref.op.ID, msg)
		default:
			failed++
		}
	}
	out(fmt.Sprintf("Finished: %d moved back, %d couldn't be undone.", undone, failed))
	if failed > 0 {
		return fmt.Errorf("%s couldn't be undone; they're left as they were", plural(failed, "op"))
	}
	return ctx.Err()
}

// Recover puts back whatever an interrupted or half-reversed run left in
// place, judged from the disk itself rather than the journal's last word.
func (s *Service) Recover(ctx context.Context, id, opID, by string, out func(string)) error {
	ps, eng, err := s.prepare(id)
	if err != nil {
		return err
	}
	if _, ok := ps.refs[opID]; !ok {
		return fmt.Errorf("unknown op %q", opID)
	}
	s.mu.Lock()
	st := ps.ops[opID]
	state, trouble := st.State, st.trouble
	s.mu.Unlock()
	if state != StateAttention {
		return fmt.Errorf("op %s doesn't need attention", opID)
	}
	if trouble == nil {
		return errors.New("there's no record of what this op did; check it by hand, then mark it resolved")
	}
	defer s.setCurrent(ps, "")
	s.setCurrent(ps, opID)
	defer s.notify(id)

	var inEffect []Step
	for _, sr := range trouble.steps {
		// Rollback steps are judged through the forward steps they
		// reversed; a step recorded as failed never happened (renames are
		// atomic).
		if sr.undo || sr.status == "existed" || (sr.status == "fail" && (sr.step.Action == actRename || sr.step.Action == actPrune)) {
			continue
		}
		step := sr.step
		bi := eng.branchIndex(step.Branch)
		if bi < 0 {
			return s.recoverRefused(ps, opID, fmt.Sprintf("branch %s is no longer part of the pool", step.Branch), by, out)
		}
		switch step.Action {
		case actRename:
			_, srcOK, err1 := eng.lstat(bi, step.From)
			dst, dstOK, err2 := eng.lstat(bi, step.To)
			if err := errors.Join(err1, err2); err != nil {
				return s.recoverRefused(ps, opID, err.Error(), by, out)
			}
			switch {
			case dstOK && !srcOK:
				if step.Ino != 0 && dst.Ino != step.Ino {
					return s.recoverRefused(ps, opID, fmt.Sprintf("what's at %s on %s isn't what this op moved", step.To, step.Branch), by, out)
				}
				inEffect = append(inEffect, step)
			case srcOK && !dstOK:
				// Never happened, or already reversed.
			case srcOK && dstOK:
				return s.recoverRefused(ps, opID, fmt.Sprintf("both %s and %s exist on %s", step.From, step.To, step.Branch), by, out)
			default:
				return s.recoverRefused(ps, opID, fmt.Sprintf("neither %s nor %s is on %s", step.From, step.To, step.Branch), by, out)
			}
		case actMkdir:
			// Only a folder this op is known (by inode) to have made; one
			// whose creation wasn't recorded is left, which costs nothing.
			if n, ok, _ := eng.lstat(bi, step.Path); ok && n.Type == "dir" && step.Ino != 0 && n.Ino == step.Ino {
				inEffect = append(inEffect, step)
			}
		case actRmdir:
			if _, ok, _ := eng.lstat(bi, step.Path); !ok {
				inEffect = append(inEffect, step)
			}
		case actPrune:
			// Gone from that drive: the removal happened (rmdir is atomic),
			// so the folder is recreated. Still there: it never happened.
			if _, ok, err := eng.lstat(bi, step.Path); err != nil {
				return s.recoverRefused(ps, opID, err.Error(), by, out)
			} else if !ok {
				inEffect = append(inEffect, step)
			}
		}
	}
	inverses := make([]Step, 0, len(inEffect))
	for i := len(inEffect) - 1; i >= 0; i-- {
		inverses = append(inverses, inEffect[i].inverse())
	}
	target := trouble.prev
	if trouble.mode == modeUndo {
		target = StateDone
	}
	if target == "" || target == StateAttention || target == StateRunning {
		target = StatePending
	}
	out(fmt.Sprintf("recover %s: %s to reverse", opID, plural(len(inverses), "step")))
	t := s.begin(ps, eng, opID, modeRecover, StateAttention, inverses, by, out)
	// The interrupted run's own drives may legitimately still hold its
	// paths (a folder never renamed on its second drive).
	t.inv = involve(append(append([]Step{}, trouble.planned...), inverses...))
	_, ferr, rberr := t.applyAll(inverses)
	switch {
	case ferr == nil:
		msg := "recovered: the interrupted run was reversed"
		if trouble.mode == modeUndo {
			msg = "recovered: the interrupted undo was reversed, so the op is done again"
		}
		t.end(target, msg)
		out("  " + string(target) + ": " + msg)
		return nil
	case rberr == nil:
		t.end(StateAttention, "recovery failed: "+ferr.Error())
	default:
		t.end(StateAttention, "recovery failed: "+ferr.Error()+"; then "+rberr.Error())
	}
	return fmt.Errorf("recovery failed: %w", ferr)
}

func (s *Service) recoverRefused(ps *planState, op, msg, by string, out func(string)) error {
	msg = "can't recover automatically: " + msg + ". Sort it out by hand, then mark the op resolved."
	s.refuse(ps, op, modeRecover, msg, by)
	out("  " + msg)
	return errors.New(msg)
}

// Resolve marks an op needing attention as pending, after the user has
// checked and fixed things by hand.
func (s *Service) Resolve(id, opID, by string) error {
	s.mu.Lock()
	ps, ok := s.plans[id]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown plan %q", id)
	}
	st, ok := ps.ops[opID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown op %q", opID)
	}
	if st.State != StateAttention {
		s.mu.Unlock()
		return fmt.Errorf("op %s doesn't need attention", opID)
	}
	if ps.current != "" || ps.busy {
		s.mu.Unlock()
		return errors.New("the plan is running")
	}
	if ps.journal == nil {
		s.mu.Unlock()
		return errors.New(ps.problem)
	}
	s.mu.Unlock()
	err := s.log(ps, Record{Type: recResolve, Op: opID, State: StatePending, By: by,
		Msg: "marked resolved by hand; treated as not done"}, true)
	s.notify(id)
	return err
}

// Check runs the preflight for the selected ops without changing anything:
// every check a run makes except reading files to compare with keepers.
func (s *Service) Check(ctx context.Context, id string, sel Selection, out func(string)) error {
	ps, eng, err := s.prepare(id)
	if err != nil {
		return err
	}
	if ps.blocked != "" {
		return errors.New(ps.blocked)
	}
	refs, err := ps.resolve(sel)
	if err != nil {
		return err
	}
	var ok, blocked int
	for i, ref := range refs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch s.stateOf(ps, ref.op.ID) {
		case StateDone, StateAttention:
			continue
		}
		res := &CheckResult{TS: time.Now().UnixMilli()}
		if pl, err := eng.plan(ctx, ref.op, false, nil); err != nil {
			res.Msg = err.Error()
			blocked++
			out(fmt.Sprintf("blocked %s: %s", ref.op.ID, err))
		} else {
			res.OK, res.Steps, res.Drives = true, len(pl.steps), pl.drives
			ok++
		}
		s.mu.Lock()
		ps.ops[ref.op.ID].check = res
		s.mu.Unlock()
		if i%200 == 199 {
			s.notify(id)
		}
	}
	s.notify(id)
	out(fmt.Sprintf("Checked: %d ready, %d blocked.", ok, blocked))
	return nil
}

// --- views ------------------------------------------------------------------

// PlanSummary is a plan in the list.
type PlanSummary struct {
	ID         string          `json:"id"`
	Title      string          `json:"title"`
	Root       string          `json:"root"`
	CreatedAt  string          `json:"createdAt,omitempty"`
	CreatedBy  string          `json:"createdBy,omitempty"`
	ImportedAt int64           `json:"importedAt,omitempty"`
	ImportedBy string          `json:"importedBy,omitempty"`
	Archived   bool            `json:"archived"`
	Ops        int             `json:"ops"`
	Counts     map[OpState]int `json:"counts"`
	Bytes      int64           `json:"bytes"`
	BytesDone  int64           `json:"bytesDone"`
	Running    string          `json:"running,omitempty"`
	Problem    string          `json:"problem,omitempty"`
}

// BatchView is a batch with its counts.
type BatchView struct {
	ID     string          `json:"id"`
	Title  string          `json:"title"`
	Notes  string          `json:"notes,omitempty"`
	Ops    int             `json:"ops"`
	Counts map[OpState]int `json:"counts"`
	Kinds  map[string]int  `json:"kinds"`
	Bytes  int64           `json:"bytes"`
}

// PlanDetail is one plan with its batches.
type PlanDetail struct {
	PlanSummary
	Notes         string      `json:"notes,omitempty"`
	DuplicatesDir string      `json:"duplicatesDir,omitempty"`
	Warnings      []string    `json:"warnings"`
	Batches       []BatchView `json:"batches"`
	RootInfo      *Root       `json:"rootInfo,omitempty"`
}

// OpView is one op with its state.
type OpView struct {
	ID      string       `json:"id"`
	Batch   string       `json:"batch"`
	Kind    string       `json:"kind"`
	From    string       `json:"from"`
	To      string       `json:"to"`
	Type    string       `json:"type"`
	Bytes   int64        `json:"bytes"` // -1 when unknown (folders without a total)
	With    []Item       `json:"with,omitempty"`
	Keeper  string       `json:"keeper,omitempty"`
	Sidecar string       `json:"sidecar,omitempty"` // gather: match | move
	Note    string       `json:"note,omitempty"`
	State   OpState      `json:"state"`
	Msg     string       `json:"msg,omitempty"`
	TS      int64        `json:"ts,omitempty"`
	Check   *CheckResult `json:"check,omitempty"`
	CanUndo bool         `json:"canUndo"`
}

func opBytes(op *Op) int64 {
	var n int64 = -1
	for _, it := range op.Items() {
		var b int64 = -1
		switch {
		case it.Expect.Size != nil:
			b = *it.Expect.Size
		case it.Expect.Bytes != nil:
			b = *it.Expect.Bytes
		}
		if b >= 0 {
			n = max(n, 0) + b
		}
	}
	return n
}

func (ps *planState) stateFor(id string) OpState {
	if ps.current == id {
		return StateRunning
	}
	return ps.ops[id].State
}

// summary must be called with s.mu held.
func (ps *planState) summary() PlanSummary {
	problem := ps.problem
	if problem == "" {
		problem = ps.blocked
	}
	sum := PlanSummary{ID: ps.id, Counts: map[OpState]int{}, Problem: problem,
		Archived: ps.archived, Running: ps.current,
		ImportedAt: ps.importedAt, ImportedBy: ps.importedBy}
	if ps.plan == nil {
		sum.Title = ps.id
		return sum
	}
	p := ps.plan
	sum.Title, sum.Root, sum.CreatedAt, sum.CreatedBy = p.Title, p.Root, p.CreatedAt, p.CreatedBy
	sum.Ops = len(ps.order)
	for _, id := range ps.order {
		state := ps.stateFor(id)
		sum.Counts[state]++
		if b := opBytes(ps.refs[id].op); b > 0 {
			sum.Bytes += b
			if state == StateDone {
				sum.BytesDone += b
			}
		}
	}
	return sum
}

// Plans lists plans, newest import first.
func (s *Service) Plans(includeArchived bool) []PlanSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []PlanSummary{}
	for _, ps := range s.plans {
		if ps.archived && !includeArchived {
			continue
		}
		out = append(out, ps.summary())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ImportedAt != out[j].ImportedAt {
			return out[i].ImportedAt > out[j].ImportedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Plan returns one plan's detail.
func (s *Service) Plan(id string) (PlanDetail, error) {
	s.mu.Lock()
	ps, ok := s.plans[id]
	if !ok {
		s.mu.Unlock()
		return PlanDetail{}, fmt.Errorf("unknown plan %q", id)
	}
	d := PlanDetail{PlanSummary: ps.summary(), Warnings: append([]string{}, ps.warnings...), Batches: []BatchView{}}
	var rootName string
	if p := ps.plan; p != nil {
		d.Notes, d.DuplicatesDir, rootName = p.Notes, p.DuplicatesDir, p.Root
		for bi := range p.Batches {
			b := &p.Batches[bi]
			bv := BatchView{ID: b.ID, Title: b.Title, Notes: b.Notes, Ops: len(b.Ops),
				Counts: map[OpState]int{}, Kinds: map[string]int{}}
			for oi := range b.Ops {
				op := &b.Ops[oi]
				bv.Counts[ps.stateFor(op.ID)]++
				bv.Kinds[op.Kind]++
				if n := opBytes(op); n > 0 {
					bv.Bytes += n
				}
			}
			d.Batches = append(d.Batches, bv)
		}
	}
	s.mu.Unlock()
	if rc, ok := s.rootConfig(rootName); ok {
		r := inspectRoot(rc)
		d.RootInfo = &r
	}
	return d, nil
}

// OpFilter narrows an op listing.
type OpFilter struct {
	Batch  string
	State  string
	Query  string
	Offset int
	Limit  int
}

// OpsPage is one page of ops.
type OpsPage struct {
	Ops    []OpView `json:"ops"`
	Total  int      `json:"total"`
	Offset int      `json:"offset"`
	Limit  int      `json:"limit"`
}

// Ops lists a plan's ops.
func (s *Service) Ops(id string, f OpFilter) (OpsPage, error) {
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 200
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, ok := s.plans[id]
	if !ok {
		return OpsPage{}, fmt.Errorf("unknown plan %q", id)
	}
	page := OpsPage{Ops: []OpView{}, Offset: f.Offset, Limit: f.Limit}
	if ps.plan == nil {
		return page, nil
	}
	q := strings.ToLower(f.Query)
	for _, opID := range ps.order {
		ref := ps.refs[opID]
		op := ref.op
		batch := ps.plan.Batches[ref.batch].ID
		st := ps.ops[opID]
		state := ps.stateFor(opID)
		if f.Batch != "" && batch != f.Batch {
			continue
		}
		if f.State != "" {
			switch f.State {
			case "blocked":
				if st.check == nil || st.check.OK || state == StateDone {
					continue
				}
			default:
				if string(state) != f.State {
					continue
				}
			}
		}
		if q != "" && !strings.Contains(strings.ToLower(op.ID+"\x00"+op.From+"\x00"+op.To+"\x00"+op.Note), q) {
			continue
		}
		page.Total++
		if page.Total <= f.Offset || len(page.Ops) >= f.Limit {
			continue
		}
		v := OpView{
			ID: op.ID, Batch: batch, Kind: op.Kind, From: op.From, To: op.To,
			Type: op.Expect.Type, Bytes: opBytes(op), With: op.With, Note: op.Note,
			State: state, Msg: st.Msg, TS: st.TS, Check: st.check,
			CanUndo: state == StateDone && len(st.done) > 0,
		}
		if op.Keeper != nil {
			v.Keeper, v.Sidecar = op.Keeper.Path, op.SidecarMode()
		}
		page.Ops = append(page.Ops, v)
	}
	return page, nil
}

// Journal returns a plan's journal, newest first.
func (s *Service) Journal(id string, offset, limit int) ([]Record, int, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	s.mu.Lock()
	ps, ok := s.plans[id]
	s.mu.Unlock()
	if !ok {
		return nil, 0, fmt.Errorf("unknown plan %q", id)
	}
	if ps.journal == nil {
		return []Record{}, 0, nil
	}
	return ps.journal.tail(offset, limit)
}

// --- helpers ------------------------------------------------------------------

// writeDurable writes data to path through a temporary file, fsyncing the
// file and its folder so a crash can't leave it empty or missing.
func writeDurable(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func fmtBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
