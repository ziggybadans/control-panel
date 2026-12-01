// Package files exposes configured directory trees ("roots") to the panel's
// general file manager. All path handling is delegated to mcfiles.Resolve,
// which confines every operation to its root — lexically (no "..") and
// physically (symlinks may not lead outside).
package files

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ziggybadans/control-panel/internal/config"
	"github.com/ziggybadans/control-panel/internal/mcfiles"
)

// Root is one browsable tree.
type Root struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly"`
}

type Service struct {
	roots []Root
}

func New(cfgRoots []config.FilesRoot) *Service {
	s := &Service{}
	for _, r := range cfgRoots {
		s.roots = append(s.roots, Root{Name: r.Name, Path: r.Path, ReadOnly: r.ReadOnly})
	}
	return s
}

func (s *Service) Configured() bool { return len(s.roots) > 0 }

func (s *Service) Roots() []Root {
	out := make([]Root, len(s.roots))
	copy(out, s.roots)
	return out
}

func (s *Service) Get(name string) (Root, error) {
	for _, r := range s.roots {
		if r.Name == name {
			return r, nil
		}
	}
	return Root{}, fmt.Errorf("unknown root %q", name)
}

// StreamZip writes a zip of the file or directory at rel directly to w
// (nothing is staged on disk). Entries are stored uncompressed: downloads
// are LAN-bound and mostly media, so raw throughput beats deflate.
//
// Anything inside the tree that can't be read (a folder or file without
// permission, a file that vanished) is skipped rather than ending the stream
// early, so one unreadable item doesn't cut the zip short. An error is only
// returned when the walk itself can't go on, or writing to w fails.
func StreamZip(ctx context.Context, root, rel string, w io.Writer) error {
	src, err := ZipSource(root, rel)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(w)
	err = filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if path == src {
				return err
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir // unreadable folder: leave it out
			}
			return nil
		}
		relInSrc, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(relInSrc)
		if name == "." {
			if d.IsDir() {
				return nil
			}
			name = filepath.Base(src) // zipping a single regular file
		}
		if d.IsDir() {
			// Kernel pseudo-filesystems (/proc, /sys, /dev, /run…) are not
			// user data, and some of their files lie about being regular
			// (/proc/kcore); matters when a root spans the whole system.
			if isPseudoFS(path) {
				return filepath.SkipDir
			}
			_, err := zw.Create(name + "/")
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		// Open before writing the entry header, so an unreadable file is
		// left out instead of appearing empty.
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = name
		hdr.Method = zip.Store
		entry, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = io.Copy(entry, f)
		return err
	})
	if err != nil {
		return err
	}
	return zw.Close()
}

// ZipSource resolves what StreamZip would read, so a caller can refuse a
// bad path with a proper error before it starts a download response.
func ZipSource(root, rel string) (string, error) {
	src, err := mcfiles.Resolve(root, rel, true)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(src); err != nil {
		return "", err
	}
	return src, nil
}
