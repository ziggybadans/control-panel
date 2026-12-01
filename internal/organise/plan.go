// Package organise runs reviewed reorganisation plans over a storage pool
// without ever losing data.
//
// A plan is a list of moves written elsewhere (by a planning session that
// can only read the pool) and imported here for review. Nothing in this
// package deletes or overwrites a file:
//
//   - every move is a rename that refuses to replace anything
//     (renameat2 RENAME_NOREPLACE), done directly on the pool's branch
//     drives so it never copies data and never crosses a filesystem;
//   - each op re-checks its source against what the planner saw (type,
//     size, modification time) immediately before acting, and refuses if
//     anything changed;
//   - every step is written to an fsync'd journal before it happens, so an
//     interrupted op can always be found and rolled back, and every
//     finished op can be undone;
//   - "gather" ops move a duplicate into the root's duplicates folder only
//     after its keeper (outside that folder, a different file) is confirmed
//     byte-identical, sidecar included. Nothing is deleted;
//   - paths are resolved without following symbolic links (openat2 on
//     Linux), and undo/recovery act only on the same inode that moved.
//
// The only removals this package performs are rmdir of an empty folder:
// one it created itself, or one an "rmdir" op names (a folder a move or a
// gather emptied). The kernel refuses rmdir of any folder with content, so
// no file and no non-empty folder can be removed; an rmdir op's undo
// recreates the folder with its permissions and owner.
package organise

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

// Format and Version identify plan files.
const (
	Format  = "control-panel/organise-plan"
	Version = 1
)

// Plan is one reviewed set of moves over a configured root.
type Plan struct {
	Format    string `json:"format"`
	Version   int    `json:"version"`
	ID        string `json:"id"`
	Title     string `json:"title"`
	Root      string `json:"root"`
	CreatedAt string `json:"createdAt,omitempty"`
	CreatedBy string `json:"createdBy,omitempty"`
	Notes     string `json:"notes,omitempty"`
	// DuplicatesDir is where gather ops put duplicates (relative to the
	// root). It must match the root's configured duplicates folder; move
	// ops may not touch it and no keeper may be inside it.
	DuplicatesDir string  `json:"duplicatesDir,omitempty"`
	Batches       []Batch `json:"batches"`
}

// Batch groups ops that are reviewed and run together.
type Batch struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Notes string `json:"notes,omitempty"`
	Ops   []Op   `json:"ops"`
}

// Op kinds.
const (
	KindMove   = "move"
	KindGather = "gather"
	// KindRmdir removes one empty folder (From; no To). It refuses unless
	// the folder is still there, still a folder and empty on every drive
	// when it runs; the kernel refuses a folder with anything in it anyway.
	// Its undo recreates the folder.
	KindRmdir = "rmdir"
)

// Op is one unit of work: a move of From to To, plus its macOS "._name"
// sidecar (With) when it has one. A unit runs all-or-nothing: if any part
// fails, the parts already moved go back.
type Op struct {
	ID     string  `json:"id"`
	Kind   string  `json:"kind"`
	From   string  `json:"from"`
	To     string  `json:"to"`
	Expect Expect  `json:"expect"`
	With   []Item  `json:"with,omitempty"`
	Keeper *Keeper `json:"keeper,omitempty"`
	Note   string  `json:"note,omitempty"`
}

// Item is a companion move inside an op: only ever the main item's ._
// sidecar, from dir(From)/._name(From) to dir(To)/._name(To).
type Item struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Expect Expect `json:"expect"`
}

// Expect is what the planner saw at a path. The op refuses to run unless
// the path still matches.
type Expect struct {
	// Type is "file" or "dir".
	Type string `json:"type"`
	// Size in bytes (files, required).
	Size *int64 `json:"size,omitempty"`
	// MtimeNs is the modification time in Unix nanoseconds (required). For
	// folders it is compared with the time mergerfs reports with
	// func.getattr=newest: the copy with the newest whole second, the later
	// branch on a tie, with that copy's nanoseconds (see mergedMtime).
	MtimeNs *int64 `json:"mtimeNs,omitempty"`
	// Children is the number of entries directly inside a folder (required
	// for folders; names merged across branches). Folder mtimes only move
	// in coarse kernel ticks, so this catches quick edits they miss.
	Children *int `json:"children,omitempty"`
	// Bytes is the total size of a folder's contents, for display only.
	Bytes *int64 `json:"bytes,omitempty"`
}

// VerifyBytes is the only keeper verification: the duplicate is compared
// with its keeper byte for byte right before it moves.
const VerifyBytes = "bytes"

// Sidecar modes for gathers whose duplicate has a ._ sidecar.
const (
	// SidecarMatch (the default): the keeper must have a byte-identical
	// sidecar, so no Mac metadata (Finder tags, resource forks) exists
	// only in the duplicates folder.
	SidecarMatch = "match"
	// SidecarMove: move the sidecar with its file even if it differs. Only
	// when you accept losing its metadata once the duplicates are emptied.
	SidecarMove = "move"
)

// Keeper is the copy a gathered duplicate is identical to. It stays where
// it is; the gather refuses unless it exists and matches.
type Keeper struct {
	Path    string `json:"path"`
	Expect  Expect `json:"expect"`
	Verify  string `json:"verify,omitempty"`
	Sidecar string `json:"sidecar,omitempty"`
}

// Items returns the op's main move followed by its companions.
func (o *Op) Items() []Item {
	out := make([]Item, 0, 1+len(o.With))
	out = append(out, Item{From: o.From, To: o.To, Expect: o.Expect})
	return append(out, o.With...)
}

// SidecarMode returns how a gather treats its ._ sidecar.
func (o *Op) SidecarMode() string {
	if o.Keeper == nil || o.Keeper.Sidecar == "" {
		return SidecarMatch
	}
	return o.Keeper.Sidecar
}

// Rules are the root's path restrictions applied when a plan is imported
// and again before every op runs.
type Rules struct {
	// Protect lists trees nothing may move out of, into, or above.
	Protect []string
	// Pin lists folders that must stay where they are; their contents
	// may move.
	Pin []string
	// Duplicates is the root's duplicates folder ("" = none configured,
	// and then nothing may be gathered).
	Duplicates string
	// Transient lists trees whose contents can vanish on their own
	// (download folders an app cleans up): never accepted as a keeper.
	Transient []string
}

// ValidationError lists every problem found in a plan.
type ValidationError struct {
	Problems []string
}

func (e *ValidationError) Error() string {
	const show = 20
	var b strings.Builder
	fmt.Fprintf(&b, "plan has %d problem(s)", len(e.Problems))
	for i, p := range e.Problems {
		if i == show {
			fmt.Fprintf(&b, "\n  … and %d more", len(e.Problems)-show)
			break
		}
		b.WriteString("\n  - ")
		b.WriteString(p)
	}
	return b.String()
}

// MaxPlanBytes bounds an imported plan file.
const MaxPlanBytes = 64 << 20

// Parse decodes a plan, rejecting unknown fields so a typo can't silently
// drop a safety setting.
func Parse(r io.Reader) (*Plan, error) {
	dec := json.NewDecoder(io.LimitReader(r, MaxPlanBytes+1))
	dec.DisallowUnknownFields()
	var p Plan
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("not a valid plan file: %w", err)
	}
	if dec.More() {
		return nil, errors.New("not a valid plan file: extra data after the plan")
	}
	return &p, nil
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// Validate checks the plan's structure and paths. rules may be nil (format
// check only). Warnings are worth showing but don't block the import.
func (p *Plan) Validate(rules *Rules) (warnings []string, err error) {
	var probs []string
	bad := func(format string, args ...any) { probs = append(probs, fmt.Sprintf(format, args...)) }

	if p.Format != Format {
		bad("format must be %q", Format)
	}
	if p.Version != Version {
		bad("version must be %d", Version)
	}
	if !idRe.MatchString(p.ID) {
		bad("id %q: use 1-100 of a-z 0-9 . _ - (starting with a letter or digit)", p.ID)
	}
	if strings.TrimSpace(p.Title) == "" {
		bad("title is required")
	}
	if p.Root == "" {
		bad("root is required")
	}
	if len(p.Batches) == 0 {
		bad("plan has no batches")
	}

	// The duplicates folder is the root's (config); a plan may restate it
	// but not choose another.
	dupDir := p.DuplicatesDir
	if rules != nil && rules.Duplicates != "" {
		if dupDir != "" && dupDir != rules.Duplicates {
			bad("duplicatesDir %q isn't the root's duplicates folder (%s)", dupDir, rules.Duplicates)
		}
		dupDir = rules.Duplicates
	}
	if dupDir != "" {
		if e := checkRel(dupDir); e != nil {
			bad("duplicatesDir: %s", e)
			dupDir = ""
		}
	}

	batchIDs := map[string]bool{}
	opIDs := map[string]bool{}
	froms := map[string]string{} // path -> op id
	tos := map[string]string{}
	var keepers [][2]string // {keeper path, op id}
	var moveFroms []string
	type placed struct {
		path, op string
		pos      int
	}
	var rmdirs, touched []placed // rmdir folders; every path any op touches
	gathers := 0
	nops := 0

	for bi := range p.Batches {
		b := &p.Batches[bi]
		where := fmt.Sprintf("batch %q", b.ID)
		if !idRe.MatchString(b.ID) {
			bad("batch #%d: id %q: use 1-100 of a-z 0-9 . _ -", bi+1, b.ID)
		} else if batchIDs[b.ID] {
			bad("%s: duplicate batch id", where)
		}
		batchIDs[b.ID] = true
		if strings.TrimSpace(b.Title) == "" {
			bad("%s: title is required", where)
		}
		if len(b.Ops) == 0 {
			bad("%s: no ops", where)
		}
		for oi := range b.Ops {
			op := &b.Ops[oi]
			nops++
			w := fmt.Sprintf("op %q", op.ID)
			if !idRe.MatchString(op.ID) {
				bad("%s op #%d: id %q: use 1-100 of a-z 0-9 . _ -", where, oi+1, op.ID)
			} else if opIDs[op.ID] {
				bad("%s: duplicate op id", w)
			}
			opIDs[op.ID] = true

			if op.Kind == KindRmdir {
				if op.To != "" {
					bad("%s: rmdir ops have no destination (leave out to)", w)
				}
				if len(op.With) > 0 {
					bad("%s: rmdir ops have no companions", w)
				}
				if op.Keeper != nil {
					bad("%s: only gather ops have a keeper", w)
				}
				if e := op.Expect.checkRmdir(); e != nil {
					bad("%s expect: %s", w, e)
				}
				if e := checkRel(op.From); e != nil {
					bad("%s from: %s", w, e)
					continue
				}
				if prev, dup := froms[op.From]; dup {
					bad("%s: %s is already taken by op %q", w, op.From, prev)
				}
				froms[op.From] = op.ID
				if dupDir != "" && (within(op.From, dupDir) || within(dupDir, op.From)) {
					bad("%s: plans don't remove the duplicates folder or anything in it", w)
				}
				if rules != nil {
					for _, e := range rules.rmdirViolations(op.From) {
						bad("%s: %s", w, e)
					}
				}
				rmdirs = append(rmdirs, placed{op.From, op.ID, nops})
				touched = append(touched, placed{op.From, op.ID, nops})
				continue
			}

			for _, c := range op.With {
				if c.From != sidecarOf(op.From) || c.To != sidecarOf(op.To) {
					bad("%s: a companion can only be the ._ sidecar of %s (to %s)", w, op.From, sidecarOf(op.To))
				}
				if c.Expect.Type != "file" {
					bad("%s: a sidecar is a file", w)
				}
			}
			if len(op.With) > 1 {
				bad("%s: at most one companion (the ._ sidecar)", w)
			}
			switch op.Kind {
			case KindMove:
				if op.Keeper != nil {
					bad("%s: only gather ops have a keeper", w)
				}
			case KindGather:
				gathers++
				if op.Keeper == nil {
					bad("%s: gather ops need a keeper", w)
				}
			default:
				bad("%s: kind must be %q, %q or %q", w, KindMove, KindGather, KindRmdir)
			}

			for ii, it := range op.Items() {
				iw := w
				if ii > 0 {
					iw = fmt.Sprintf("%s companion #%d", w, ii)
				}
				ok := true
				if e := checkRel(it.From); e != nil {
					bad("%s from: %s", iw, e)
					ok = false
				}
				if e := checkRel(it.To); e != nil {
					bad("%s to: %s", iw, e)
					ok = false
				}
				if e := it.Expect.check(); e != nil {
					bad("%s expect: %s", iw, e)
				}
				if !ok {
					continue
				}
				if it.From == it.To {
					bad("%s: from and to are the same", iw)
				}
				if within(it.To, it.From) {
					bad("%s: can't move %s into itself", iw, it.From)
				}
				if prev, dup := froms[it.From]; dup {
					bad("%s: %s is already moved by op %q", iw, it.From, prev)
				}
				froms[it.From] = op.ID
				if prev, dup := tos[it.To]; dup {
					bad("%s: %s is already the destination of op %q", iw, it.To, prev)
				}
				tos[it.To] = op.ID
				if dupDir != "" {
					if within(it.From, dupDir) {
						bad("%s: can't move things out of the duplicates folder", iw)
					}
					if op.Kind == KindGather && !within(it.To, dupDir) {
						bad("%s: gather destinations must be inside %s", iw, dupDir)
					}
					if op.Kind == KindMove && within(it.To, dupDir) {
						bad("%s: only gather ops may put things in %s", iw, dupDir)
					}
					if it.From == dupDir || within(dupDir, it.From) {
						bad("%s: moving %s would move the duplicates folder", iw, it.From)
					}
				}
				if op.Kind == KindMove {
					moveFroms = append(moveFroms, it.From)
				}
				touched = append(touched, placed{it.From, op.ID, nops}, placed{it.To, op.ID, nops})
				if rules != nil {
					for _, e := range rules.violations(it.From, it.To) {
						bad("%s: %s", iw, e)
					}
				}
			}

			if op.Kind == KindGather && op.Keeper != nil {
				k := op.Keeper
				if e := checkRel(k.Path); e != nil {
					bad("%s keeper: %s", w, e)
				} else {
					if k.Path == op.From || within(k.Path, op.From) || within(op.From, k.Path) {
						bad("%s: the keeper can't be the duplicate itself", w)
					}
					keepers = append(keepers, [2]string{k.Path, op.ID})
				}
				if k.Expect.Type != "file" {
					bad("%s keeper: only files can be keepers", w)
				}
				if op.Expect.Type != "file" {
					bad("%s: only files can be gathered", w)
				}
				if e := k.Expect.check(); e != nil {
					bad("%s keeper expect: %s", w, e)
				}
				if op.Expect.Size != nil && k.Expect.Size != nil && *op.Expect.Size != *k.Expect.Size {
					bad("%s: duplicate and keeper differ in size", w)
				}
				if op.Expect.Size != nil && *op.Expect.Size == 0 {
					bad("%s: empty files aren't gathered (every empty file \"matches\")", w)
				}
				if k.Verify != "" && k.Verify != VerifyBytes {
					bad("%s keeper verify: must be %q", w, VerifyBytes)
				}
				if k.Sidecar != "" && k.Sidecar != SidecarMatch && k.Sidecar != SidecarMove {
					bad("%s keeper sidecar: must be %q or %q", w, SidecarMatch, SidecarMove)
				}
				if dupDir != "" && within(k.Path, dupDir) {
					bad("%s: the keeper %s is inside the duplicates folder, so it doesn't count as a copy that stays", w, k.Path)
				}
				if rules != nil {
					for _, t := range rules.Transient {
						if within(k.Path, t) {
							bad("%s: the keeper %s is in %s, whose contents can vanish on their own", w, k.Path, t)
						}
					}
				}
			}
		}
	}
	// With the root's rules in hand, the duplicates folder must be the
	// root's: a plan choosing its own could treat another plan's
	// duplicates folder as ordinary storage.
	if rules != nil && rules.Duplicates == "" && (gathers > 0 || p.DuplicatesDir != "") {
		bad("the root has no duplicates folder configured (duplicates: in config.yaml), so nothing can be gathered")
	} else if gathers > 0 && dupDir == "" {
		bad("plan has gather ops but no duplicates folder")
	}
	if nops > 200000 {
		bad("plan has %d ops; split it (max 200000)", nops)
	}

	// A keeper must never be gathered itself: two copies gathered as each
	// other's duplicate would leave no copy outside the duplicates folder.
	kinds := p.opKinds()
	for _, k := range keepers {
		for a := k[0]; a != ""; a = parentOf(a) {
			id, hit := froms[a]
			if !hit {
				continue
			}
			if kinds[id] == KindGather {
				bad("op %q: its keeper %s is itself gathered by op %q", k[1], k[0], id)
			} else {
				warnings = append(warnings, fmt.Sprintf(
					"op %q: its keeper %s is moved by op %q; run that op after this one or the gather will refuse",
					k[1], k[0], id))
			}
		}
	}
	moveSet := make(map[string]bool, len(moveFroms))
	for _, f := range moveFroms {
		moveSet[f] = true
	}
	nested := append([]string{}, moveFroms...)
	for _, r := range rmdirs {
		nested = append(nested, r.path)
	}
	sort.Strings(nested)
	for _, f := range nested {
		for a := parentOf(f); a != ""; a = parentOf(a) {
			if moveSet[a] {
				warnings = append(warnings, fmt.Sprintf(
					"%s is inside %s, which another op moves: order matters, and the later op will refuse if its source is gone",
					f, a))
				break
			}
		}
	}
	// A folder can only be removed once everything inside it has gone, so
	// an rmdir op placed before an op that touches something inside its
	// folder will refuse (children first, then parents).
	for _, r := range rmdirs {
		for _, o := range touched {
			if o.op != r.op && o.path != r.path && within(o.path, r.path) && o.pos > r.pos {
				warnings = append(warnings, fmt.Sprintf(
					"op %q removes %s before op %q, which touches %s inside it: it will refuse because the folder isn't empty yet",
					r.op, r.path, o.op, o.path))
				break
			}
		}
	}

	if len(probs) > 0 {
		return warnings, &ValidationError{Problems: probs}
	}
	return warnings, nil
}

func (p *Plan) opKinds() map[string]string {
	out := map[string]string{}
	for bi := range p.Batches {
		for oi := range p.Batches[bi].Ops {
			out[p.Batches[bi].Ops[oi].ID] = p.Batches[bi].Ops[oi].Kind
		}
	}
	return out
}

// parentOf returns the parent of a relative path ("" at the top).
func parentOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

func (e Expect) check() error {
	switch e.Type {
	case "file":
		if e.Size == nil || *e.Size < 0 {
			return errors.New("files need a size")
		}
		if e.MtimeNs == nil {
			return errors.New("files need mtimeNs")
		}
		if e.Children != nil {
			return errors.New("children is for folders")
		}
	case "dir":
		if e.Size != nil {
			return errors.New("size is for files (use bytes for a folder's total)")
		}
		if e.MtimeNs == nil || e.Children == nil {
			return errors.New("folders need mtimeNs and children, so a changed folder is noticed")
		}
		if *e.Children < 0 {
			return errors.New("children can't be negative")
		}
	default:
		return errors.New(`type must be "file" or "dir"`)
	}
	return nil
}

// checkRmdir: an rmdir op's expect is only {"type": "dir"}. What it checks
// happens when it runs (still there, the same folder, empty on every
// drive); a plan-time time or entry count would only go stale as other ops
// empty the folder.
func (e Expect) checkRmdir() error {
	if e.Type != "dir" {
		return errors.New(`an rmdir op removes a folder: type must be "dir"`)
	}
	if e.Size != nil || e.MtimeNs != nil || e.Children != nil || e.Bytes != nil {
		return errors.New("an rmdir op checks the folder is empty when it runs; leave size, mtimeNs, children and bytes out")
	}
	return nil
}

// rmdirViolations reports why removing dir would break the root's rules.
func (r *Rules) rmdirViolations(dir string) []string {
	var out []string
	for _, p := range r.Protect {
		if within(dir, p) || within(p, dir) {
			out = append(out, fmt.Sprintf("%s is protected (%s), so it isn't removed", dir, p))
		}
	}
	for _, p := range r.Pin {
		if within(p, dir) {
			out = append(out, fmt.Sprintf("%s is pinned in place, so it isn't removed", p))
		}
	}
	return out
}

// violations reports how a move from -> to breaks the root's rules.
func (r *Rules) violations(from, to string) []string {
	var out []string
	for _, p := range r.Protect {
		switch {
		case within(from, p):
			out = append(out, fmt.Sprintf("%s is inside protected %s", from, p))
		case within(p, from):
			out = append(out, fmt.Sprintf("moving %s would move protected %s", from, p))
		}
		if within(to, p) {
			out = append(out, fmt.Sprintf("%s is inside protected %s", to, p))
		}
	}
	for _, p := range r.Pin {
		if within(p, from) {
			out = append(out, fmt.Sprintf("moving %s would move %s, which is pinned in place", from, p))
		}
	}
	return out
}

// checkRel validates a root-relative path: no leading or trailing slash,
// no empty, "." or ".." components, each name at most 255 bytes.
func checkRel(p string) error {
	if p == "" {
		return errors.New("path is empty")
	}
	if strings.ContainsRune(p, 0) {
		return errors.New("path contains a NUL byte")
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("%q must be relative, with no leading or trailing slash", p)
	}
	if len(p) > 4000 {
		return errors.New("path is longer than 4000 bytes")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%q has an empty, \".\" or \"..\" component", p)
		}
		if len(seg) > 255 {
			return fmt.Errorf("%q has a name longer than 255 bytes", p)
		}
	}
	return nil
}

// within reports whether p is dir or inside it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// CheckRule validates a configured protect/pin entry.
func CheckRule(p string) error { return checkRel(p) }
