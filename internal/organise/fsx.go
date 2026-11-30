package organise

import (
	"errors"
	"strings"
)

// The filesystem primitives the engine uses, one implementation per
// platform (fs_linux.go, fs_darwin.go, fs_other.go). Every path is relative
// to a branch drive and is resolved without following symbolic links or
// crossing into another filesystem, so a symlink planted anywhere in a path
// can never redirect a rename, a keeper comparison, or a protect check:
//
//	fsLstat    what a path holds (never follows the last component either)
//	fsRename   renameat2(RENAME_NOREPLACE), only if the source is still the
//	           same inode as when the op was planned
//	fsMkdir    create a folder (never an existing one), with given mode/owner
//	fsRmdir    remove a folder only if it is empty and is the one we made
//	fsOpenFile open a regular file for comparison (no access-time update)
//	fsNames    list a folder

// node is what a path holds.
type node struct {
	Stat
	Dev   uint64
	Attrs DirAttrs
}

var (
	errSymlink = errors.New("the path goes through a symbolic link or into another filesystem, so it's refused")
	errNotOurs = errors.New("folder isn't the one this op created")
)

func baseOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// sidecarOf is the macOS AppleDouble partner of rel ("dir/._name").
func sidecarOf(rel string) string {
	if d := parentOf(rel); d != "" {
		return d + "/._" + baseOf(rel)
	}
	return "._" + rel
}
