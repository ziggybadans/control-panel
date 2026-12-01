package organise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// Step actions. These are the only things the engine ever does to a disk.
const (
	actRename = "rename" // renameat2(RENAME_NOREPLACE) on one branch
	actMkdir  = "mkdir"  // create a folder (never an existing one)
	actRmdir  = "rmdir"  // remove a folder this engine created, only if empty
	// actPrune removes an empty folder an rmdir op names: only that same
	// folder (by inode), and only if empty, which the kernel enforces.
	// Unlike actRmdir it fails, rather than leaving the folder in place,
	// when the folder isn't empty, isn't the one checked, or is gone.
	actPrune = "prune"
)

// Step is one atomic change on one branch. Paths are root-relative.
type Step struct {
	Action string    `json:"action"`
	Branch string    `json:"branch"`
	From   string    `json:"from,omitempty"`
	To     string    `json:"to,omitempty"`
	Path   string    `json:"path,omitempty"`
	Attrs  *DirAttrs `json:"attrs,omitempty"`
	// Ino identifies what the step acts on: the file or folder a rename
	// moves (a rename keeps the inode), or the folder a mkdir created.
	// Renames, undos and recoveries act only if that same inode is there.
	Ino uint64 `json:"ino,omitempty"`
	// Post is what a rename left at To, checked again before an undo.
	Post *Stat `json:"post,omitempty"`
}

// DirAttrs are the permissions and owner given to a created folder.
type DirAttrs struct {
	Mode uint32 `json:"mode"`
	UID  int    `json:"uid"`
	GID  int    `json:"gid"`
	// MtimeNs, when set, is the folder's original time, restored (best
	// effort) when a removed folder is recreated by an undo.
	MtimeNs int64 `json:"mtimeNs,omitempty"`
}

// Stat is what a path looked like.
type Stat struct {
	Type    string `json:"type"` // file | dir | symlink | other
	Size    int64  `json:"size,omitempty"`
	MtimeNs int64  `json:"mtimeNs,omitempty"`
	Ino     uint64 `json:"ino,omitempty"`
}

func (s Step) inverse() Step {
	switch s.Action {
	case actRename:
		return Step{Action: actRename, Branch: s.Branch, From: s.To, To: s.From, Ino: s.Ino}
	case actMkdir:
		return Step{Action: actRmdir, Branch: s.Branch, Path: s.Path, Attrs: s.Attrs, Ino: s.Ino}
	case actRmdir, actPrune:
		return Step{Action: actMkdir, Branch: s.Branch, Path: s.Path, Attrs: s.Attrs}
	}
	return s
}

func (s Step) String() string {
	drive := filepath.Base(s.Branch)
	switch s.Action {
	case actRename:
		return fmt.Sprintf("rename %s -> %s [%s]", s.From, s.To, drive)
	default:
		return fmt.Sprintf("%s %s [%s]", s.Action, s.Path, drive)
	}
}

var (
	errExisted  = errors.New("folder already exists")
	errNotEmpty = errors.New("folder isn't empty")
)

// engine applies steps to one root's branches.
type engine struct {
	root *Root
	// dupDir is the root's duplicates folder: only gathers put things in
	// it, nothing moves out of it, and no keeper may be inside it.
	dupDir string
}

func (e *engine) branch(bi int) string { return e.root.Branches[bi].Path }

// abs is a branch path for display and mock seeding only; the engine
// itself goes through the fs* primitives.
func (e *engine) abs(bi int, rel string) string {
	if rel == "" {
		return e.branch(bi)
	}
	return filepath.Join(e.branch(bi), filepath.FromSlash(rel))
}

func (e *engine) branchIndex(path string) int {
	for i, b := range e.root.Branches {
		if b.Path == path {
			return i
		}
	}
	return -1
}

func (e *engine) lstat(bi int, rel string) (node, bool, error) { return fsLstat(e.branch(bi), rel) }

// locate returns the branches holding rel and what each one has there.
func (e *engine) locate(rel string) ([]int, []node, error) {
	var idx []int
	var nodes []node
	for i := range e.root.Branches {
		n, ok, err := e.lstat(i, rel)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			idx = append(idx, i)
			nodes = append(nodes, n)
		}
	}
	return idx, nodes, nil
}

// existsAnywhere returns the branch holding rel, or "" if none does. A
// destination must be free on every branch: mergerfs shows the union, so a
// name taken on another drive is taken.
func (e *engine) existsAnywhere(rel string) (string, error) {
	return e.takenElsewhere(rel, nil)
}

// involvement records, for each path, the branches a run renames it on.
// A folder spread over several drives is renamed one drive at a time, so
// while a run is under way its own destination legitimately exists on the
// drives already done; only the other drives must stay free.
type involvement map[string]map[string]bool

func involve(steps []Step) involvement {
	inv := involvement{}
	add := func(path, branch string) {
		if inv[path] == nil {
			inv[path] = map[string]bool{}
		}
		inv[path][branch] = true
	}
	for _, s := range steps {
		if s.Action == actRename {
			add(s.From, s.Branch)
			add(s.To, s.Branch)
		}
	}
	return inv
}

// takenElsewhere returns a branch outside own holding rel.
func (e *engine) takenElsewhere(rel string, own map[string]bool) (string, error) {
	for i, b := range e.root.Branches {
		if own[b.Path] {
			continue
		}
		_, ok, err := e.lstat(i, rel)
		if err != nil {
			return "", err
		}
		if ok {
			return b.Path, nil
		}
	}
	return "", nil
}

// apply performs one step. happened reports whether the disk changed, even
// when err is set (a folder created whose permissions then failed). inv
// says which drives the run itself works on (see involvement).
func (e *engine) apply(s *Step, inv involvement) (happened bool, err error) {
	bi := e.branchIndex(s.Branch)
	if bi < 0 {
		return false, fmt.Errorf("branch %s is no longer part of %s", s.Branch, e.root.Name)
	}
	switch s.Action {
	case actRename:
		if _, ok, err := e.lstat(bi, s.From); err != nil {
			return false, err
		} else if !ok {
			return false, fmt.Errorf("%s isn't there any more", s.From)
		}
		// Same drive: RENAME_NOREPLACE refuses. Other drives: a name taken
		// there since the op was checked would merge into this one in the
		// pool view, so refuse that too.
		if where, err := e.takenElsewhere(s.To, inv[s.To]); err != nil {
			return false, err
		} else if where != "" {
			return false, fmt.Errorf("%s already exists (on %s)", s.To, where)
		}
		if err := fsRename(e.branch(bi), s.From, s.To, s.Ino); err != nil {
			return false, err
		}
		if n, ok, err := e.lstat(bi, s.To); err == nil && ok {
			st := n.Stat
			s.Post = &st
			if s.Ino == 0 {
				s.Ino = n.Ino
			}
		}
		return true, nil

	case actMkdir:
		// A file of that name on another drive would hide the folder.
		for j := range e.root.Branches {
			if j == bi {
				continue
			}
			if n, ok, err := e.lstat(j, s.Path); err != nil {
				return false, err
			} else if ok && n.Type != "dir" {
				return false, fmt.Errorf("%s is a %s on %s, not a folder", s.Path, n.Type, e.branch(j))
			}
		}
		ino, created, err := fsMkdir(e.branch(bi), s.Path, s.Attrs)
		if created {
			s.Ino = ino
			s.Post = &Stat{Type: "dir", Ino: ino}
		}
		return created, err

	case actRmdir:
		removed, err := fsRmdir(e.branch(bi), s.Path, s.Ino)
		return removed, err

	case actPrune:
		// Never without the inode checked moments ago: that's what makes
		// sure it's the same empty folder, not one put in its place.
		if s.Ino == 0 {
			return false, fmt.Errorf("no folder identity recorded for %s, so it isn't removed", s.Path)
		}
		removed, err := fsRmdir(e.branch(bi), s.Path, s.Ino)
		switch {
		case errors.Is(err, errNotEmpty):
			n := 0
			if names, lerr := fsNames(e.branch(bi), s.Path); lerr == nil {
				n = len(names)
			}
			return false, fmt.Errorf("%s isn't empty any more on %s (%s), so it stays", s.Path, filepath.Base(e.branch(bi)), entries(n))
		case errors.Is(err, errNotOurs):
			return false, fmt.Errorf("%s on %s isn't the folder that was checked, so it stays", s.Path, filepath.Base(e.branch(bi)))
		case err != nil:
			return false, err
		case !removed:
			return false, fmt.Errorf("%s isn't on %s any more", s.Path, filepath.Base(e.branch(bi)))
		}
		return true, nil
	}
	return false, fmt.Errorf("unknown step %q", s.Action)
}

func modeBits(m uint32) os.FileMode {
	fm := os.FileMode(m & 0o777)
	if m&0o4000 != 0 {
		fm |= os.ModeSetuid
	}
	if m&0o2000 != 0 {
		fm |= os.ModeSetgid
	}
	if m&0o1000 != 0 {
		fm |= os.ModeSticky
	}
	return fm
}

func syncDir(p string) {
	if f, err := os.Open(p); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

// plannedOp is an op turned into steps against the disk as it is now.
type plannedOp struct {
	steps  []Step
	drives int
	// For gathers: what was compared, re-checked after the move.
	dup, keeper node
	keeperBi    int
}

// plan checks an op against the disk and returns the steps to carry it
// out. Any mismatch with what the planner saw is a refusal; nothing has
// been changed when plan returns. verify runs the keeper comparison for
// gather ops (reads both files); a preflight check skips it.
func (e *engine) plan(ctx context.Context, op *Op, verify bool, progress func(done, total int64)) (*plannedOp, error) {
	if e.root.Problem != "" {
		return nil, errors.New(e.root.Problem)
	}
	if op.Kind == KindRmdir {
		return e.planRmdir(op)
	}
	for _, w := range op.With {
		if w.From != sidecarOf(op.From) || w.To != sidecarOf(op.To) {
			return nil, fmt.Errorf("companion %s isn't the ._ sidecar of %s", w.From, op.From)
		}
	}
	out := &plannedOp{}
	planned := map[string]bool{}
	drives := map[int]bool{}
	var mainNode node
	mainBi := -1

	for _, it := range op.Items() {
		if v := e.root.rules().violations(it.From, it.To); len(v) > 0 {
			return nil, errors.New(v[0])
		}
		if d := e.dupDir; d != "" {
			switch {
			case within(it.From, d):
				return nil, fmt.Errorf("%s is in the duplicates folder %s; nothing moves out of it", it.From, d)
			case op.Kind == KindMove && within(it.To, d):
				return nil, fmt.Errorf("only gathers put things in the duplicates folder %s", d)
			case op.Kind == KindGather && !within(it.To, d):
				return nil, fmt.Errorf("%s isn't inside the duplicates folder %s", it.To, d)
			}
		}
		srcs, nodes, err := e.locate(it.From)
		if err != nil {
			return nil, err
		}
		if len(srcs) == 0 {
			return nil, fmt.Errorf("%s isn't there any more", it.From)
		}
		typ := nodes[0].Type
		for _, n := range nodes[1:] {
			if n.Type != typ {
				return nil, fmt.Errorf("%s is a %s on one drive and a %s on another; sort that out by hand first", it.From, typ, n.Type)
			}
		}
		if typ != "file" && typ != "dir" {
			return nil, fmt.Errorf("only files and folders are moved, and %s is a %s", it.From, typ)
		}
		if typ != it.Expect.Type {
			return nil, fmt.Errorf("%s is now a %s; the plan expected a %s", it.From, typ, it.Expect.Type)
		}
		for _, bi := range srcs {
			if e.root.Branches[bi].Mode == "RO" {
				return nil, fmt.Errorf("%s is on read-only branch %s", it.From, e.branch(bi))
			}
		}
		switch typ {
		case "file":
			if len(srcs) > 1 {
				return nil, fmt.Errorf("%s exists on %d drives; sort that out by hand first", it.From, len(srcs))
			}
			n := nodes[0]
			if n.Size != *it.Expect.Size {
				return nil, fmt.Errorf("%s changed size since the plan was made (%d bytes now, %d then)", it.From, n.Size, *it.Expect.Size)
			}
			if n.MtimeNs != *it.Expect.MtimeNs {
				return nil, fmt.Errorf("%s was modified since the plan was made", it.From)
			}
			if it.From == op.From {
				mainNode, mainBi = n, srcs[0]
			}
		case "dir":
			// Compared with the time mergerfs shows for the folder, which is
			// what the planner recorded (see mergedMtime).
			if it.Expect.MtimeNs != nil && mergedMtime(nodes) != *it.Expect.MtimeNs {
				return nil, fmt.Errorf("%s changed since the plan was made (something was added, removed or renamed inside it)", it.From)
			}
			if it.Expect.Children != nil {
				n, err := e.countChildren(srcs, it.From)
				if err != nil {
					return nil, err
				}
				if n != *it.Expect.Children {
					return nil, fmt.Errorf("%s now has %d entries; the plan expected %d", it.From, n, *it.Expect.Children)
				}
			}
		}
		if where, err := e.existsAnywhere(it.To); err != nil {
			return nil, err
		} else if where != "" {
			return nil, fmt.Errorf("%s already exists (on %s)", it.To, where)
		}
		for k, bi := range srcs {
			missing, err := e.missingParents(bi, it.To)
			if err != nil {
				return nil, err
			}
			for _, d := range missing {
				key := strconv.Itoa(bi) + "\x00" + d
				if planned[key] {
					continue
				}
				planned[key] = true
				attrs, err := e.attrsFor(bi, d)
				if err != nil {
					return nil, err
				}
				out.steps = append(out.steps, Step{Action: actMkdir, Branch: e.branch(bi), Path: d, Attrs: &attrs})
			}
			out.steps = append(out.steps, Step{Action: actRename, Branch: e.branch(bi), From: it.From, To: it.To, Ino: nodes[k].Ino})
			drives[bi] = true
		}
	}

	if op.Kind == KindGather {
		if mainBi < 0 {
			return nil, errors.New("only files can be gathered")
		}
		kBi, kn, err := e.checkKeeper(ctx, op, mainBi, mainNode, verify, progress)
		if err != nil {
			return nil, err
		}
		out.dup, out.keeper, out.keeperBi = mainNode, kn, kBi
	}
	out.drives = len(drives)
	return out, nil
}

// planRmdir checks an rmdir op against the disk: the folder must be there,
// a real folder (not a symlink or a file) on every drive that has it, on no
// read-only drive, outside the duplicates folder and the root's protected
// and pinned paths, and empty on every drive right now. Its plan-time time
// and entry count aren't compared: removing what was inside changed both.
// Each step carries the inode seen here, and the removal refuses any other.
func (e *engine) planRmdir(op *Op) (*plannedOp, error) {
	if len(op.With) > 0 || op.To != "" || op.Keeper != nil {
		return nil, errors.New("an rmdir op removes one folder: no destination, companion or keeper")
	}
	if err := checkRel(op.From); err != nil {
		return nil, err
	}
	if v := e.root.rules().rmdirViolations(op.From); len(v) > 0 {
		return nil, errors.New(v[0])
	}
	if d := e.dupDir; d != "" && (within(op.From, d) || within(d, op.From)) {
		return nil, fmt.Errorf("%s is the duplicates folder or inside it; plans don't remove those", op.From)
	}
	srcs, nodes, err := e.locate(op.From)
	if err != nil {
		return nil, err
	}
	if len(srcs) == 0 {
		return nil, fmt.Errorf("%s isn't there any more", op.From)
	}
	for k, n := range nodes {
		if n.Type != "dir" {
			return nil, fmt.Errorf("%s is a %s on %s, not a folder, so it isn't removed", op.From, n.Type, filepath.Base(e.branch(srcs[k])))
		}
		if e.root.Branches[srcs[k]].Mode == "RO" {
			return nil, fmt.Errorf("%s is on read-only branch %s", op.From, e.branch(srcs[k]))
		}
	}
	if n, err := e.countChildren(srcs, op.From); err != nil {
		return nil, err
	} else if n > 0 {
		return nil, fmt.Errorf("%s isn't empty: %s", op.From, entries(n))
	}
	out := &plannedOp{drives: len(srcs)}
	for k, bi := range srcs {
		a := nodes[k].Attrs
		a.MtimeNs = nodes[k].MtimeNs
		out.steps = append(out.steps, Step{Action: actPrune, Branch: e.branch(bi), Path: op.From, Ino: nodes[k].Ino, Attrs: &a})
	}
	return out, nil
}

func entries(n int) string {
	if n == 1 {
		return "1 entry"
	}
	return fmt.Sprintf("%d entries", n)
}

// missingParents lists the folders above rel that branch bi lacks,
// outermost first.
func (e *engine) missingParents(bi int, rel string) ([]string, error) {
	var missing []string
	for d := parentOf(rel); d != ""; d = parentOf(d) {
		n, ok, err := e.lstat(bi, d)
		if err != nil {
			return nil, err
		}
		if ok {
			if n.Type != "dir" {
				return nil, fmt.Errorf("%s isn't a folder", d)
			}
			break
		}
		// Taken by a file on another drive: the folder would be hidden.
		for j := range e.root.Branches {
			if j == bi {
				continue
			}
			if n, ok, err := e.lstat(j, d); err != nil {
				return nil, err
			} else if ok && n.Type != "dir" {
				return nil, fmt.Errorf("%s is a %s on %s, not a folder", d, n.Type, e.branch(j))
			}
		}
		missing = append([]string{d}, missing...)
	}
	return missing, nil
}

// attrsFor picks permissions and owner for a folder about to be created on
// branch bi: copied from the same folder on another drive (as mergerfs
// does), else from the nearest folder above it on this drive.
func (e *engine) attrsFor(bi int, d string) (DirAttrs, error) {
	for j := range e.root.Branches {
		if j == bi {
			continue
		}
		if n, ok, err := e.lstat(j, d); err == nil && ok && n.Type == "dir" {
			return n.Attrs, nil
		}
	}
	for a := parentOf(d); ; a = parentOf(a) {
		if n, ok, err := e.lstat(bi, a); err == nil && ok && n.Type == "dir" {
			return n.Attrs, nil
		}
		if a == "" {
			break
		}
	}
	return DirAttrs{}, fmt.Errorf("can't work out permissions for new folder %s", d)
}

// mergedMtime is the modification time mergerfs shows for a path held by
// these copies when func.getattr=newest, which is what the planner sees.
// nodes must be in branch order, as locate returns them; for a mergerfs
// root that is mergerfs's own live branch order.
//
// mergerfs (checked against 2.33.5, src/policy_newest.cpp) compares whole
// seconds only, lets a later branch win a tie, and then reports that
// branch's full timestamp. So when copies share a second, the time shown is
// the last of them, which isn't always the one with the most nanoseconds.
func mergedMtime(nodes []node) int64 {
	var shown, best int64
	for i, n := range nodes {
		if sec := unixSec(n.MtimeNs); i == 0 || sec >= best {
			best, shown = sec, n.MtimeNs
		}
	}
	return shown
}

// unixSec is the whole-second part of a time in Unix nanoseconds (st_mtime
// of st_mtim), rounding down before 1970 as the kernel does.
func unixSec(ns int64) int64 {
	s := ns / 1e9
	if ns%1e9 < 0 {
		s--
	}
	return s
}

func (e *engine) countChildren(srcs []int, rel string) (int, error) {
	names := map[string]bool{}
	for _, bi := range srcs {
		list, err := fsNames(e.branch(bi), rel)
		if err != nil {
			return 0, err
		}
		for _, n := range list {
			names[n] = true
		}
	}
	return len(names), nil
}

// locateFile finds a regular file that must exist on exactly one drive.
func (e *engine) locateFile(rel, what string) (int, node, error) {
	srcs, nodes, err := e.locate(rel)
	if err != nil {
		return -1, node{}, err
	}
	switch {
	case len(srcs) == 0:
		return -1, node{}, fmt.Errorf("%s %s is missing", what, rel)
	case len(srcs) > 1:
		return -1, node{}, fmt.Errorf("%s %s exists on %d drives; sort that out by hand first", what, rel, len(srcs))
	case nodes[0].Type != "file":
		return -1, node{}, fmt.Errorf("%s %s is a %s, not a file", what, rel, nodes[0].Type)
	}
	return srcs[0], nodes[0], nil
}

// checkKeeper confirms a gather leaves an identical copy outside the
// duplicates folder: the keeper must be present, unchanged, a different
// file, and (with verify) byte-identical, and so must its ._ sidecar
// unless the plan chose to move a differing one.
func (e *engine) checkKeeper(ctx context.Context, op *Op, dupBi int, dup node, verify bool, progress func(done, total int64)) (int, node, error) {
	k := op.Keeper
	fail := func(err error) (int, node, error) { return -1, node{}, err }
	if e.dupDir == "" {
		return fail(errors.New("the root has no duplicates folder configured, so nothing is gathered"))
	}
	if within(k.Path, e.dupDir) {
		return fail(fmt.Errorf("the keeper %s is inside the duplicates folder, so it doesn't count as a copy that stays", k.Path))
	}
	for _, t := range e.root.Transient {
		if within(k.Path, t) {
			return fail(fmt.Errorf("the keeper %s is in %s, whose contents can vanish on their own", k.Path, t))
		}
	}
	kBi, kn, err := e.locateFile(k.Path, "the keeper")
	if err != nil {
		return fail(fmt.Errorf("%w, so this copy stays where it is", err))
	}
	if k.Expect.Size != nil && kn.Size != *k.Expect.Size {
		return fail(fmt.Errorf("the keeper %s changed size since the plan was made", k.Path))
	}
	if k.Expect.MtimeNs != nil && kn.MtimeNs != *k.Expect.MtimeNs {
		return fail(fmt.Errorf("the keeper %s was modified since the plan was made", k.Path))
	}
	if kn.Size != dup.Size {
		return fail(fmt.Errorf("the keeper %s is %d bytes and this copy is %d", k.Path, kn.Size, dup.Size))
	}
	if kn.Dev == dup.Dev && kn.Ino == dup.Ino {
		return fail(fmt.Errorf("the keeper %s is the same file as this copy", k.Path))
	}

	side := sidecarOf(op.From)
	sideInPlan := len(op.With) == 1
	if !sideInPlan {
		if where, err := e.existsAnywhere(side); err != nil {
			return fail(err)
		} else if where != "" {
			return fail(fmt.Errorf("its sidecar %s isn't part of the plan, so it would be left behind", side))
		}
	}
	matchSide := sideInPlan && k.Sidecar != SidecarMove
	var kSideBi, sideBi int
	if matchSide {
		if kSideBi, _, err = e.locateFile(sidecarOf(k.Path), "the keeper's sidecar"); err != nil {
			return fail(fmt.Errorf("%w: this copy's ._ sidecar (Mac metadata such as Finder tags or a resource fork) has no match next to the keeper", err))
		}
		if sideBi, _, err = e.locateFile(side, "the sidecar"); err != nil {
			return fail(err)
		}
	}
	if !verify {
		return kBi, kn, nil
	}

	if err := e.compare(ctx, dupBi, op.From, &dup, kBi, k.Path, &kn, progress); err != nil {
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		return fail(fmt.Errorf("not identical to the keeper %s: %w", k.Path, err))
	}
	if matchSide {
		if err := e.compare(ctx, sideBi, side, nil, kSideBi, sidecarOf(k.Path), nil, nil); err != nil {
			if ctx.Err() != nil {
				return fail(ctx.Err())
			}
			return fail(fmt.Errorf("its ._ sidecar differs from the keeper's (%w); the Mac metadata in it would be lost", err))
		}
	}
	// The keeper must still be the file just compared.
	if _, now, err := e.locateFile(k.Path, "the keeper"); err != nil {
		return fail(err)
	} else if now.Ino != kn.Ino || now.Size != kn.Size || now.MtimeNs != kn.MtimeNs {
		return fail(fmt.Errorf("the keeper %s changed while it was being compared", k.Path))
	}
	return kBi, kn, nil
}

// compare opens two files without following symlinks, checks they are the
// expected inodes (when given), and compares their contents in full.
func (e *engine) compare(ctx context.Context, aBi int, aRel string, aWant *node, bBi int, bRel string, bWant *node, progress func(done, total int64)) error {
	fa, na, err := fsOpenFile(e.branch(aBi), aRel)
	if err != nil {
		return err
	}
	defer fa.Close()
	fb, nb, err := fsOpenFile(e.branch(bBi), bRel)
	if err != nil {
		return err
	}
	defer fb.Close()
	if (aWant != nil && na.Ino != aWant.Ino) || (bWant != nil && nb.Ino != bWant.Ino) {
		return errors.New("a file was replaced while being checked")
	}
	return compareFiles(ctx, fa, fb, progress)
}

// verifyPost checks that every part of the op landed: each destination is
// on every drive its source was on, no source is left behind, and nothing
// is now a file on one drive and a folder on another (mergerfs would hide
// one of them).
func (e *engine) verifyPost(op *Op, steps []Step) error {
	if op.Kind == KindRmdir {
		// Gone from every drive: a copy left on one would still show in
		// the pool.
		if where, err := e.existsAnywhere(op.From); err != nil {
			return err
		} else if where != "" {
			return fmt.Errorf("%s is still on %s", op.From, where)
		}
		return nil
	}
	for _, s := range steps {
		if s.Action != actRename {
			continue
		}
		bi := e.branchIndex(s.Branch)
		if bi < 0 {
			return fmt.Errorf("branch %s vanished", s.Branch)
		}
		if _, ok, err := e.lstat(bi, s.To); err != nil || !ok {
			return fmt.Errorf("%s didn't arrive on %s", s.To, s.Branch)
		}
	}
	for _, it := range op.Items() {
		if where, err := e.existsAnywhere(it.From); err != nil {
			return err
		} else if where != "" {
			return fmt.Errorf("%s is still on %s", it.From, where)
		}
		_, nodes, err := e.locate(it.To)
		if err != nil {
			return err
		}
		for _, n := range nodes[1:] {
			if n.Type != nodes[0].Type {
				return fmt.Errorf("%s is a %s on one drive and a %s on another", it.To, nodes[0].Type, n.Type)
			}
		}
		for d := parentOf(it.To); d != ""; d = parentOf(d) {
			_, nodes, err := e.locate(d)
			if err != nil {
				return err
			}
			for _, n := range nodes {
				if n.Type != "dir" {
					return fmt.Errorf("%s is a %s on a drive, where a folder belongs", d, n.Type)
				}
			}
		}
	}
	return nil
}

// verifyGather re-checks, after the move, that the keeper is still the
// file it was compared with and the moved copy wasn't changed in the
// moment before the rename. Either changing is a failure (and rolls back).
func (e *engine) verifyGather(op *Op, pl *plannedOp) error {
	if op.Kind != KindGather {
		return nil
	}
	if _, now, err := e.locateFile(op.Keeper.Path, "the keeper"); err != nil {
		return err
	} else if now.Ino != pl.keeper.Ino || now.Size != pl.keeper.Size || now.MtimeNs != pl.keeper.MtimeNs {
		return fmt.Errorf("the keeper %s changed during the move", op.Keeper.Path)
	}
	if _, now, err := e.locateFile(op.To, "the moved copy"); err != nil {
		return err
	} else if now.Ino != pl.dup.Ino || now.Size != pl.dup.Size || now.MtimeNs != pl.dup.MtimeNs {
		return fmt.Errorf("%s changed during the move", op.From)
	}
	return nil
}

// compareFiles checks that two open files have identical contents, reading
// both in full and in parallel (they usually sit on different drives), and
// that neither changed while being read.
func compareFiles(ctx context.Context, fa, fb *os.File, progress func(done, total int64)) error {
	sa, err := fa.Stat()
	if err != nil {
		return err
	}
	sb, err := fb.Stat()
	if err != nil {
		return err
	}
	if sa.Size() != sb.Size() {
		return fmt.Errorf("sizes differ (%d and %d bytes)", sa.Size(), sb.Size())
	}
	size := sa.Size()
	const chunk = 4 << 20
	bufA, bufB := make([]byte, chunk), make([]byte, chunk)
	var off int64
	for off < size {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := int(min(int64(chunk), size-off))
		errB := make(chan error, 1)
		go func() {
			_, err := io.ReadFull(fb, bufB[:n])
			errB <- err
		}()
		_, errA := io.ReadFull(fa, bufA[:n])
		if err := <-errB; err != nil {
			return fmt.Errorf("read %s: %w", fb.Name(), err)
		}
		if errA != nil {
			return fmt.Errorf("read %s: %w", fa.Name(), errA)
		}
		if !bytes.Equal(bufA[:n], bufB[:n]) {
			return fmt.Errorf("contents differ at byte %d", off+int64(firstDiff(bufA[:n], bufB[:n])))
		}
		off += int64(n)
		if progress != nil {
			progress(off, size)
		}
	}
	// Nothing appended or rewritten while it was read.
	for _, f := range []struct {
		f    *os.File
		then os.FileInfo
	}{{fa, sa}, {fb, sb}} {
		now, err := f.f.Stat()
		if err != nil {
			return err
		}
		if now.Size() != f.then.Size() || !now.ModTime().Equal(f.then.ModTime()) {
			return fmt.Errorf("%s changed while it was being compared", f.f.Name())
		}
	}
	return nil
}

func firstDiff(a, b []byte) int {
	for i := range a {
		if a[i] != b[i] {
			return i
		}
	}
	return len(a)
}
