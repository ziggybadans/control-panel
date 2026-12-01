//go:build linux

package organise

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Every lookup below a branch goes through openat2 with these flags: the
// kernel refuses any symbolic link (even ones that stay inside the branch),
// any "magic" /proc link, any escape above the branch, and any crossing
// into another mount. Kernels before 5.6 have no openat2, and get no moves.
const resolveFlags = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV

func openBeneath(dirfd int, rel string, flags int) (int, error) {
	if rel == "" {
		rel = "."
	}
	fd, err := unix.Openat2(dirfd, rel, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: resolveFlags})
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV) {
		return -1, fmt.Errorf("%s: %w", rel, errSymlink)
	}
	return fd, err
}

func branchFD(branch string) (int, error) {
	return unix.Open(branch, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// parentFD opens rel's parent folder (readable, so it can be fsync'd) and
// returns it with rel's last name.
func parentFD(branch, rel string) (int, string, error) {
	root, err := branchFD(branch)
	if err != nil {
		return -1, "", err
	}
	defer unix.Close(root)
	fd, err := openBeneath(root, parentOf(rel), unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return -1, "", err
	}
	return fd, baseOf(rel), nil
}

func missing(err error) bool { return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) }

func nodeOf(st *unix.Stat_t) node {
	n := node{Dev: st.Dev}
	n.Ino = st.Ino
	n.MtimeNs = st.Mtim.Nano()
	n.Attrs = DirAttrs{Mode: st.Mode & 0o7777, UID: int(st.Uid), GID: int(st.Gid)}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		n.Type, n.Size = "file", st.Size
	case unix.S_IFDIR:
		n.Type = "dir"
	case unix.S_IFLNK:
		n.Type = "symlink"
	default:
		n.Type = "other"
	}
	return n
}

func fsLstat(branch, rel string) (node, bool, error) {
	var st unix.Stat_t
	if rel == "" {
		if err := unix.Lstat(branch, &st); err != nil {
			return node{}, false, err
		}
		return nodeOf(&st), true, nil
	}
	pfd, base, err := parentFD(branch, rel)
	if err != nil {
		if missing(err) {
			return node{}, false, nil
		}
		return node{}, false, err
	}
	defer unix.Close(pfd)
	if err := unix.Fstatat(pfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if missing(err) {
			return node{}, false, nil
		}
		return node{}, false, err
	}
	return nodeOf(&st), true, nil
}

func fsRename(branch, from, to string, ino uint64) error {
	fp, fb, err := parentFD(branch, from)
	if err != nil {
		return err
	}
	defer unix.Close(fp)
	tp, tb, err := parentFD(branch, to)
	if err != nil {
		return err
	}
	defer unix.Close(tp)
	if ino != 0 {
		var st unix.Stat_t
		if err := unix.Fstatat(fp, fb, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if st.Ino != ino {
			return fmt.Errorf("%s is no longer the same file or folder", from)
		}
	}
	if err := unix.Renameat2(fp, fb, tp, tb, unix.RENAME_NOREPLACE); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	// Durable before the step is journaled as done.
	_ = unix.Fsync(fp)
	_ = unix.Fsync(tp)
	return nil
}

func fsMkdir(branch, rel string, a *DirAttrs) (ino uint64, created bool, err error) {
	pfd, base, err := parentFD(branch, rel)
	if err != nil {
		return 0, false, err
	}
	defer unix.Close(pfd)
	if err := unix.Mkdirat(pfd, base, 0o700); err != nil {
		if errors.Is(err, unix.EEXIST) {
			var st unix.Stat_t
			if unix.Fstatat(pfd, base, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR {
				return 0, false, errExisted
			}
		}
		return 0, false, err
	}
	fd, err := openBeneath(pfd, base, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return 0, true, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, true, err
	}
	if a != nil {
		if err := unix.Fchmod(fd, a.Mode); err != nil {
			return st.Ino, true, err
		}
		if int(st.Uid) != a.UID || int(st.Gid) != a.GID {
			if err := unix.Fchown(fd, a.UID, a.GID); err != nil {
				return st.Ino, true, err
			}
		}
		if a.MtimeNs != 0 {
			// Best effort: the original time of a folder an undo recreates
			// (recreating its contents afterwards moves it on again).
			ts := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, unix.NsecToTimespec(a.MtimeNs)}
			_ = unix.UtimesNanoAt(pfd, base, ts, unix.AT_SYMLINK_NOFOLLOW)
		}
	}
	_ = unix.Fsync(pfd)
	return st.Ino, true, nil
}

func fsRmdir(branch, rel string, ino uint64) (bool, error) {
	pfd, base, err := parentFD(branch, rel)
	if err != nil {
		if missing(err) {
			return false, nil
		}
		return false, err
	}
	defer unix.Close(pfd)
	var st unix.Stat_t
	if err := unix.Fstatat(pfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if missing(err) {
			return false, nil
		}
		return false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false, fmt.Errorf("%s isn't a folder any more", rel)
	}
	if ino != 0 && st.Ino != ino {
		return false, errNotOurs
	}
	if err := unix.Unlinkat(pfd, base, unix.AT_REMOVEDIR); err != nil {
		if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) {
			return false, errNotEmpty
		}
		return false, err
	}
	_ = unix.Fsync(pfd)
	return true, nil
}

func fsOpenFile(branch, rel string) (*os.File, node, error) {
	root, err := branchFD(branch)
	if err != nil {
		return nil, node{}, err
	}
	defer unix.Close(root)
	// O_NOATIME needs root or the file's owner; reading as anyone else
	// falls back to a plain open. O_NONBLOCK: a FIFO swapped in after the
	// type check mustn't hang the job (it's ignored for regular files),
	// and the type is checked again on the open descriptor below.
	const flags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOCTTY
	fd, err := openBeneath(root, rel, flags|unix.O_NOATIME)
	if errors.Is(err, unix.EPERM) {
		fd, err = openBeneath(root, rel, flags)
	}
	if err != nil {
		return nil, node{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, node{}, err
	}
	n := nodeOf(&st)
	if n.Type != "file" {
		unix.Close(fd)
		return nil, node{}, fmt.Errorf("%s isn't a regular file", rel)
	}
	return os.NewFile(uintptr(fd), filepath.Join(branch, rel)), n, nil
}

func fsNames(branch, rel string) ([]string, error) {
	root, err := branchFD(branch)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)
	fd, err := openBeneath(root, rel, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(branch, rel))
	defer f.Close()
	return f.Readdirnames(-1)
}

// renameNoReplace is the bare primitive (used for the panel's own files).
func renameNoReplace(oldpath, newpath string) error {
	err := unix.Renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, unix.RENAME_NOREPLACE)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

// detectPool inspects the mount at root: for a mergerfs mount, its live
// branch list; otherwise the filesystem type it sits on.
func detectPool(root string) (pool poolInfo, err error) {
	mounts, err := readMountInfo()
	if err != nil {
		return pool, err
	}
	pool.mountpoints = map[string]bool{}
	var hit *mountEntry
	best := -1
	for i := range mounts {
		m := &mounts[i]
		pool.mountpoints[m.point] = true
		if m.point == root {
			hit = m
		}
		// The filesystem holding root: the longest mountpoint above it.
		if (root == m.point || strings.HasPrefix(root, strings.TrimSuffix(m.point, "/")+"/")) && len(m.point) >= best {
			best = len(m.point)
			pool.fstype = m.fstype
		}
	}
	if hit == nil || hit.fstype != "fuse.mergerfs" {
		return pool, nil
	}
	pool.merged = true
	pool.getattr = mergerfsOption(root, "user.mergerfs.func.getattr")
	// The control file has the live list (it changes at runtime); the mount
	// source only shows the list at mount time, and not at all with fsname=.
	spec := mergerfsXattr(root)
	if spec == "" && strings.Contains(hit.source, "/") {
		spec = hit.source
	}
	if spec == "" {
		return pool, fmt.Errorf("%s is a mergerfs mount but its branch list can't be read", root)
	}
	for _, raw := range strings.Split(spec, ":") {
		if raw == "" {
			continue
		}
		path, mode, _ := strings.Cut(raw, "=")
		// "=RO,<minfreespace>" in newer releases: the mode is before the comma.
		mode, _, _ = strings.Cut(mode, ",")
		if mode == "" {
			mode = "RW"
		}
		matches, _ := filepath.Glob(path)
		if len(matches) == 0 {
			matches = []string{path}
		}
		for _, m := range matches {
			pool.branches = append(pool.branches, Branch{Path: filepath.Clean(m), Mode: strings.ToUpper(mode)})
		}
	}
	return pool, nil
}

func mergerfsOption(root, attr string) string {
	buf := make([]byte, 256)
	n, err := unix.Getxattr(filepath.Join(root, ".mergerfs"), attr, buf)
	if err != nil || n <= 0 {
		return ""
	}
	return strings.Trim(string(buf[:n]), "\x00\n\" ")
}

func mergerfsXattr(root string) string {
	buf := make([]byte, 16384)
	for _, attr := range []string{"user.mergerfs.branches", "user.mergerfs.srcmounts"} {
		n, err := unix.Getxattr(filepath.Join(root, ".mergerfs"), attr, buf)
		if err != nil || n <= 0 {
			continue
		}
		return strings.Trim(string(buf[:n]), "\x00\n\" ")
	}
	return ""
}

type mountEntry struct {
	point, fstype, source string
}

func readMountInfo() ([]mountEntry, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []mountEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		// id parent maj:min root mountpoint opts [optional...] - fstype source superopts
		fields := strings.Fields(sc.Text())
		sep := -1
		for i, f := range fields {
			if f == "-" {
				sep = i
				break
			}
		}
		if sep < 5 || sep+2 >= len(fields) {
			continue
		}
		out = append(out, mountEntry{
			point:  unescapeMount(fields[4]),
			fstype: fields[sep+1],
			source: unescapeMount(fields[sep+2]),
		})
	}
	return out, sc.Err()
}

// unescapeMount decodes mountinfo's octal escapes (\040 for a space).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
