//go:build !linux && !darwin

package organise

import (
	"errors"
	"os"
)

// Other platforms have no primitives the engine trusts, so nothing runs.

var errPlatform = errors.New("organise isn't supported on this platform")

func fsLstat(branch, rel string) (node, bool, error)                { return node{}, false, errPlatform }
func fsRename(branch, from, to string, ino uint64) error            { return errPlatform }
func fsMkdir(branch, rel string, a *DirAttrs) (uint64, bool, error) { return 0, false, errPlatform }
func fsRmdir(branch, rel string, ino uint64) (bool, error)          { return false, errPlatform }
func fsOpenFile(branch, rel string) (*os.File, node, error)         { return nil, node{}, errPlatform }
func fsNames(branch, rel string) ([]string, error)                  { return nil, errPlatform }
func renameNoReplace(oldpath, newpath string) error                 { return errPlatform }
func detectPool(root string) (poolInfo, error)                      { return poolInfo{}, nil }
