package wf

import "os"

// fileStatKey identifies a regular file's on-disk version for stat-validated
// caches. Any edit that changes size, mtime, mode, device, or inode misses.
type fileStatKey struct {
	size  int64
	mtime int64
	mode  os.FileMode
	dev   uint64
	ino   uint64
}

func statKeyOf(fi os.FileInfo) fileStatKey {
	k := fileStatKey{
		size:  fi.Size(),
		mtime: fi.ModTime().UnixNano(),
		mode:  fi.Mode(),
	}
	fillUnixStatKey(&k, fi)
	return k
}
