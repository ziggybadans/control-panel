package organise

// OpState is where an op stands.
type OpState string

const (
	// StatePending: not run yet.
	StatePending OpState = "pending"
	// StateDone: moved. Can be undone.
	StateDone OpState = "done"
	// StateFailed: the last attempt was refused or rolled back. Nothing on
	// disk changed; it can be retried.
	StateFailed OpState = "failed"
	// StateUndone: moved, then undone. Can run again.
	StateUndone OpState = "undone"
	// StateAttention: interrupted, or a rollback couldn't finish. Parts may
	// have moved; Recover puts them back.
	StateAttention OpState = "attention"
	// StateRunning is reported for the op in progress (never journaled).
	StateRunning OpState = "running"
	// StateUnknown: the plan's journal can't be read, so nothing is known
	// about what ran. Nothing runs, and the plan can't be deleted.
	StateUnknown OpState = "unknown"
)

// Run modes.
const (
	modeRun     = "run"
	modeUndo    = "undo"
	modeRecover = "recover"
)

// CheckResult is the outcome of a preflight check (kept in memory only).
type CheckResult struct {
	OK     bool   `json:"ok"`
	Msg    string `json:"msg,omitempty"`
	Steps  int    `json:"steps,omitempty"`
	Drives int    `json:"drives,omitempty"`
	TS     int64  `json:"ts"`
}

// runRec is one op run as rebuilt from the journal.
type runRec struct {
	id      string
	mode    string
	prev    OpState
	planned []Step
	steps   []*stepRec
}

type stepRec struct {
	n      int
	step   Step
	undo   bool
	status string // "" (outcome unknown), "did", "fail" or "existed"
}

func (rr *runRec) find(n int) *stepRec {
	for i := len(rr.steps) - 1; i >= 0; i-- {
		if rr.steps[i].n == n {
			return rr.steps[i]
		}
	}
	return nil
}

// effective returns the forward steps that took effect in a run that
// finished cleanly: what an undo has to reverse.
func (rr *runRec) effective() []Step {
	var out []Step
	for _, sr := range rr.steps {
		if !sr.undo && sr.status == "did" {
			out = append(out, sr.step)
		}
	}
	return out
}

type opState struct {
	State OpState
	Msg   string
	TS    int64
	// done holds the steps behind a finished op, for undo.
	done []Step
	// trouble is the run that left the op needing attention.
	trouble *runRec
	check   *CheckResult
}

// feed applies one journal record to the in-memory state. The same code
// rebuilds state at startup and tracks it live, so the two can't drift.
func (ps *planState) feed(r Record) {
	if r.Type == recImport {
		ps.importedAt, ps.importedBy = r.TS, r.By
		return
	}
	st := ps.ops[r.Op]
	if st == nil {
		return
	}
	switch r.Type {
	case recRefused:
		if r.Mode == modeRun {
			st.State = StateFailed
		}
		st.Msg, st.TS = r.Msg, r.TS
	case recResolve:
		st.State, st.Msg, st.TS = r.State, r.Msg, r.TS
		st.trouble, st.done = nil, nil
		delete(ps.open, r.Op)
	case recBegin:
		// A run that never ended was interrupted. The panel records that at
		// startup, but if it ever didn't, the earlier run is still the one
		// needing recovery, not the one starting now.
		if old := ps.open[r.Op]; old != nil {
			if old.mode != modeRecover || st.trouble == nil {
				st.trouble = old
			}
			st.State, st.Msg = StateAttention, interruptedMsg
		}
		ps.open[r.Op] = &runRec{id: r.Run, mode: r.Mode, prev: r.Prev, planned: r.Steps}
	case recDo:
		if rr := ps.open[r.Op]; rr != nil && rr.id == r.Run && r.Step != nil {
			rr.steps = append(rr.steps, &stepRec{n: r.N, step: *r.Step, undo: r.Undo})
		}
	case recDid, recFail:
		rr := ps.open[r.Op]
		if rr == nil || rr.id != r.Run {
			return
		}
		sr := rr.find(r.N)
		if sr == nil {
			return
		}
		switch {
		case r.Type == recFail:
			sr.status = "fail"
			if r.Step != nil {
				sr.step = *r.Step // a mkdir that failed after creating its folder carries its inode
			}
		case r.Msg == didExisted:
			sr.status = "existed"
		default:
			sr.status = "did"
			if r.Step != nil {
				sr.step = *r.Step // carries Post
			}
		}
	case recEnd:
		rr := ps.open[r.Op]
		if rr == nil || rr.id != r.Run {
			return // not the run in progress: ignore rather than guess
		}
		delete(ps.open, r.Op)
		st.State, st.Msg, st.TS = r.State, r.Msg, r.TS
		switch {
		case r.State == StateAttention:
			if rr.mode != modeRecover || st.trouble == nil {
				st.trouble = rr
			}
		case rr.mode == modeRun && r.State == StateDone:
			st.done, st.trouble = rr.effective(), nil
		case rr.mode == modeRun:
			st.done = nil
		case rr.mode == modeUndo && r.State == StateUndone:
			st.done = nil
		case rr.mode == modeUndo:
			// The undo failed and was put back: folders it removed were
			// made again, with new inodes.
			refreshDone(st, rr)
		case rr.mode == modeRecover:
			st.trouble = nil
			if r.State == StateDone {
				refreshDone(st, rr)
			} else {
				st.done = nil
			}
		}
	}
}

// refreshDone points the done list's created folders at the folders that
// exist now, after a run re-created some of them (with new inodes), so a
// later undo still recognises them as this op's.
func refreshDone(st *opState, rr *runRec) {
	fresh := map[string]uint64{}
	for _, sr := range rr.steps {
		if sr.step.Action == actMkdir && sr.status == "did" && sr.step.Ino != 0 {
			fresh[sr.step.Branch+"\x00"+sr.step.Path] = sr.step.Ino
		}
	}
	if len(fresh) == 0 {
		return
	}
	done := append([]Step(nil), st.done...)
	for i := range done {
		if done[i].Action == actMkdir {
			if ino, ok := fresh[done[i].Branch+"\x00"+done[i].Path]; ok {
				done[i].Ino = ino
			}
		}
	}
	st.done = done
}

const interruptedMsg = "interrupted: the panel stopped in the middle of this op. Recover puts back anything that moved."

// interrupted lists runs that began but never ended: the panel stopped in
// the middle of them. The caller journals an end for each.
func (ps *planState) interrupted() []Record {
	var out []Record
	for op, rr := range ps.open {
		out = append(out, Record{Type: recEnd, Op: op, Run: rr.id, State: StateAttention, Msg: interruptedMsg})
	}
	return out
}
