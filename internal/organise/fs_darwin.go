//go:build darwin

package organise

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// macOS only runs the panel in mock mode. It has no openat2, so each
// parent component is checked with lstat before use (racy, unlike Linux,
// but enough for mock mode and for the engine's tests to mean something).

func abs(branch, rel string) string {
	if rel == "" {
		return branch
	}
	return filepath.Join(branch, filepath.FromSlash(rel))
}

// parentsOK reports whether every folder above rel exists as a real folder
// (not a symlink).
func parentsOK(branch, rel string) (bool, error) {
	var parts []string
	for d := parentOf(rel); d != ""; d = parentOf(d) {
		parts = append([]string{d}, parts...)
	}
	for _, d := range parts {
		fi, err := os.Lstat(abs(branch, d))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return false, nil
			}
			return false, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return false, fmt.Errorf("%s: %w", d, errSymlink)
		}
		if !fi.IsDir() {
			return false, nil
		}
	}
	return true, nil
}

func nodeOf(fi os.FileInfo) node {
	n := node{}
	n.MtimeNs = fi.ModTime().UnixNano()
	n.Attrs = DirAttrs{Mode: uint32(fi.Mode().Perm())}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		n.Dev, n.Ino = uint64(st.Dev), st.Ino
		n.Attrs = DirAttrs{Mode: uint32(st.Mode) & 0o7777, UID: int(st.Uid), GID: int(st.Gid)}
	}
	switch m := fi.Mode(); {
	case m.IsRegular():
		n.Type, n.Size = "file", fi.Size()
	case m.IsDir():
		n.Type = "dir"
	case m&fs.ModeSymlink != 0:
		n.Type = "symlink"
	default:
		n.Type = "other"
	}
	return n
}

func fsLstat(branch, rel string) (node, bool, error) {
	if ok, err := parentsOK(branch, rel); err != nil || !ok {
		return node{}, false, err
	}
	fi, err := os.Lstat(abs(branch, rel))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return node{}, false, nil
		}
		return node{}, false, err
	}
	return nodeOf(fi), true, nil
}

func fsRename(branch, from, to string, ino uint64) error {
	for _, p := range []string{from, to} {
		if ok, err := parentsOK(branch, p); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("the folder for %s isn't there", p)
		}
	}
	if ino != 0 {
		n, ok, err := fsLstat(branch, from)
		if err != nil {
			return err
		}
		if !ok || n.Ino != ino {
			return fmt.Errorf("%s is no longer the same file or folder", from)
		}
	}
	if err := renameNoReplace(abs(branch, from), abs(branch, to)); err != nil {
		return err
	}
	syncDir(filepath.Dir(abs(branch, from)))
	syncDir(filepath.Dir(abs(branch, to)))
	return nil
}

func fsMkdir(branch, rel string, a *DirAttrs) (uint64, bool, error) {
	if ok, err := parentsOK(branch, rel); err != nil {
		return 0, false, err
	} else if !ok {
		return 0, false, fmt.Errorf("the folder for %s isn't there", rel)
	}
	p := abs(branch, rel)
	if err := os.Mkdir(p, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			if fi, lerr := os.Lstat(p); lerr == nil && fi.IsDir() {
				return 0, false, errExisted
			}
		}
		return 0, false, err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return 0, true, err
	}
	n := nodeOf(fi)
	if a != nil {
		if err := os.Chmod(p, modeBits(a.Mode)); err != nil {
			return n.Ino, true, err
		}
		if n.Attrs.UID != a.UID || n.Attrs.GID != a.GID {
			if err := os.Lchown(p, a.UID, a.GID); err != nil {
				return n.Ino, true, err
			}
		}
		if a.MtimeNs != 0 {
			// Best effort: the original time of a folder an undo recreates.
			t := time.Unix(0, a.MtimeNs)
			_ = os.Chtimes(p, t, t)
		}
	}
	syncDir(filepath.Dir(p))
	return n.Ino, true, nil
}

func fsRmdir(branch, rel string, ino uint64) (bool, error) {
	n, ok, err := fsLstat(branch, rel)
	if err != nil || !ok {
		return false, err
	}
	if n.Type != "dir" {
		return false, fmt.Errorf("%s isn't a folder any more", rel)
	}
	if ino != 0 && n.Ino != ino {
		return false, errNotOurs
	}
	if err := unix.Rmdir(abs(branch, rel)); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			return false, errNotEmpty
		}
		return false, err
	}
	syncDir(filepath.Dir(abs(branch, rel)))
	return true, nil
}

func fsOpenFile(branch, rel string) (*os.File, node, error) {
	n, ok, err := fsLstat(branch, rel)
	if err != nil {
		return nil, node{}, err
	}
	if !ok || n.Type != "file" {
		return nil, node{}, fmt.Errorf("%s isn't a regular file", rel)
	}
	f, err := os.OpenFile(abs(branch, rel), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, node{}, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, node{}, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, node{}, fmt.Errorf("%s isn't a regular file", rel)
	}
	return f, nodeOf(fi), nil
}

func fsNames(branch, rel string) ([]string, error) {
	n, ok, err := fsLstat(branch, rel)
	if err != nil {
		return nil, err
	}
	if !ok || n.Type != "dir" {
		return nil, fmt.Errorf("%s isn't a folder", rel)
	}
	f, err := os.Open(abs(branch, rel))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// renameNoReplace renames old to new atomically and fails with EEXIST if
// new exists (renamex_np with RENAME_EXCL).
func renameNoReplace(oldpath, newpath string) error {
	if err := unix.RenamexNp(oldpath, newpath, unix.RENAME_EXCL); err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

func detectPool(root string) (poolInfo, error) { return poolInfo{}, nil }
