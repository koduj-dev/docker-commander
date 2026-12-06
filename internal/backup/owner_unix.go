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
//
// A replaced entry that was a symlink (projects/ on another disk) lends what it
// pointed at; a dangling one, the data dir itself. The mode keeps the setgid
// and sticky bits as well as the permissions — a group-shared projects/ relies
// on setgid for new files to stay in the group.
func inheritOwnership(from, to string, sameEntry bool) {
	fi, err := os.Lstat(from)
	if err != nil {
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if target, err := os.Stat(from); err == nil {
			fi = target
		} else if fi, err = os.Stat(filepath.Dir(to)); err != nil {
			return
		}
	}
	if sameEntry {
		if cur, err := os.Lstat(to); err == nil && cur.IsDir() == fi.IsDir() {
			_ = os.Chmod(to, fi.Mode()&(os.ModePerm|os.ModeSetgid|os.ModeSticky))
		}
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
