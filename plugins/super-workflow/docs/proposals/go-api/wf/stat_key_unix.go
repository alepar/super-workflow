//go:build unix

package wf

import (
	"os"
	"syscall"
)

func fillUnixStatKey(k *fileStatKey, fi os.FileInfo) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		k.dev = uint64(st.Dev)
		k.ino = uint64(st.Ino)
	}
}
