//go:build unix

package backup

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// inheritOwnership gives a restored entry the owner of from, and its mode too
// when from is the entry it replaced. Owner changes need root, which is also
// the only case where they are wrong to begin with (a restore run with sudo
// over an install owned by the service account). Best effort: a failure here
// leaves the restored data intact, just owned as written.
func inheritOwnership(from, to string, sameEntry bool) {
	fi, err := os.Lstat(from)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return
	}
	if sameEntry {
		_ = os.Chmod(to, fi.Mode().Perm())
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || os.Geteuid() != 0 {
		return
	}
	uid, gid := int(st.Uid), int(st.Gid)
	_ = filepath.WalkDir(to, func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			_ = os.Lchown(p, uid, gid)
		}
		return nil
	})
}
