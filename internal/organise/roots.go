package organise

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// RootConfig is one configured root (config.yaml organise.roots).
type RootConfig struct {
	Name string
	// Path is the pool as clients see it (the mergerfs mount).
	Path string
	// Branches is the pool's drive list. Required for a mergerfs pool,
	// and it must match what mergerfs reports exactly. Without mergerfs
	// (mock mode), the listed folders act as the branches.
	Branches []string
	Protect  []string
	Pin      []string
	// Duplicates is the folder gathers put duplicates in.
	Duplicates string
	// Transient lists trees never accepted as keepers (download folders).
	Transient []string
	// folders lets plain folders stand in for branch drives on Linux too
	// (mock mode and tests only; never set from config).
	folders bool
}

// Branch is one drive (or folder) of a pool.
type Branch struct {
	Path string `json:"path"`
	// Mode is the mergerfs branch mode: RW, RO or NC. Files on an RO
	// branch are never moved.
	Mode string `json:"mode"`
}

type poolInfo struct {
	merged      bool
	branches    []Branch
	mountpoints map[string]bool
	fstype      string // filesystem the root sits on (Linux)
	getattr     string // mergerfs func.getattr policy, when readable
}

// Root is a configured root as inspected now.
type Root struct {
	Name string `json:"name"`
	Path string `json:"path"`
	// Merged is true when ops act on the pool's branch drives directly
	// (mergerfs). Renames then stay on each file's own drive and never
	// copy data.
	Merged     bool     `json:"merged"`
	Branches   []Branch `json:"branches"`
	Protect    []string `json:"protect"`
	Pin        []string `json:"pin"`
	Duplicates string   `json:"duplicates,omitempty"`
	Transient  []string `json:"transient"`
	// Problem, when set, blocks every run on this root.
	Problem string `json:"problem,omitempty"`
}

func (r *Root) rules() *Rules {
	return &Rules{Protect: r.Protect, Pin: r.Pin, Duplicates: r.Duplicates, Transient: r.Transient}
}

func (rc RootConfig) rules() *Rules {
	return &Rules{Protect: rc.Protect, Pin: rc.Pin, Duplicates: rc.Duplicates, Transient: rc.Transient}
}

// inspectRoot works out how ops act on a root and whether that's safe
// right now. It runs before every op, so a drive that drops out mid-run
// stops the run.
func inspectRoot(rc RootConfig) Root {
	r := Root{
		Name:       rc.Name,
		Path:       filepath.Clean(rc.Path),
		Protect:    append([]string{}, rc.Protect...),
		Pin:        append([]string{}, rc.Pin...),
		Duplicates: rc.Duplicates,
		Transient:  append([]string{}, rc.Transient...),
		Branches:   []Branch{},
	}
	info, err := detectPool(r.Path)
	if err != nil {
		r.Problem = err.Error()
		return r
	}
	switch {
	case info.merged:
		r.Merged = true
		r.Branches = info.branches
		if len(rc.Branches) == 0 {
			r.Problem = fmt.Sprintf("list the pool's drives under branches: in config.yaml (mergerfs reports %s), so a drive that drops out can't go unnoticed",
				branchList(info.branches))
			return r
		}
		if !sameBranches(rc.Branches, info.branches) {
			r.Problem = fmt.Sprintf("the branches in config.yaml (%s) don't match what mergerfs reports (%s)",
				strings.Join(rc.Branches, ", "), branchList(info.branches))
			return r
		}
		// Folder change detection works out the folder time this policy
		// shows clients (and the planner), from the copies on each drive in
		// this branch order (see mergedMtime).
		if info.getattr != "" && info.getattr != "newest" {
			r.Problem = fmt.Sprintf("mergerfs reports folder times with func.getattr=%s; the checks need func.getattr=newest", info.getattr)
			return r
		}
		// A drive that failed to mount leaves its mountpoint as an empty
		// folder on another filesystem. Moving half a folder's copies
		// while the other half is missing would split it.
		for _, b := range r.Branches {
			if !info.mountpoints[b.Path] {
				r.Problem = fmt.Sprintf("branch %s isn't mounted. Nothing will move until its drive is back.", b.Path)
				return r
			}
		}
	case len(rc.Branches) > 0:
		if runtime.GOOS == "linux" && !rc.folders {
			r.Problem = fmt.Sprintf("%s isn't a mergerfs mount, but config.yaml lists branches for it. Is the pool mounted?", r.Path)
			return r
		}
		r.Merged = true // mock mode: plain folders stand in for drives
		for _, b := range rc.Branches {
			r.Branches = append(r.Branches, Branch{Path: filepath.Clean(b), Mode: "RW"})
		}
	default:
		// A plain folder on a local filesystem. Never a folder inside a FUSE
		// filesystem (a subfolder of the mergerfs mount, say): renames there
		// would go through mergerfs's own multi-drive rename.
		if strings.HasPrefix(info.fstype, "fuse") && !rc.folders {
			r.Problem = fmt.Sprintf("%s is inside a %s filesystem; point the root at the mergerfs mount itself and list its branches", r.Path, info.fstype)
			return r
		}
		r.Branches = []Branch{{Path: r.Path, Mode: "RW"}}
	}
	for _, b := range r.Branches {
		fi, err := os.Stat(b.Path)
		if err != nil || !fi.IsDir() {
			r.Problem = fmt.Sprintf("branch %s isn't available", b.Path)
			return r
		}
	}
	return r
}

func sameBranches(cfg []string, got []Branch) bool {
	a := make([]string, len(cfg))
	for i, c := range cfg {
		a[i] = filepath.Clean(c)
	}
	b := make([]string, len(got))
	for i, g := range got {
		b[i] = g.Path
	}
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func branchList(bs []Branch) string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.Path
	}
	return strings.Join(out, ", ")
}
