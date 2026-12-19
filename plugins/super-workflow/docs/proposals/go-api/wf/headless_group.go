package wf

import (
	"errors"
	"syscall"
)

// listGroup lists a process group (listGroupOS; a var: a test seam).
var listGroup = listGroupOS

// observeGroup reports whether a process other than its leader belongs to
// process group pgid, and whether that was observed at all. Absence is
// sure in two cases only: the kernel says there is no such group (signal 0
// to the group finds no process), or the group was listed and holds no such
// process. Anything else (the group exists and its list could not be read)
// is not sure, and no caller takes it for an empty group.
func observeGroup(pgid int) (members, sure bool) {
	if pgid <= 0 {
		return false, true
	}
	if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
		return false, true
	}
	// The group exists (or may: EPERM is a group this user cannot signal,
	// or on macOS one of unreaped zombies only): the list decides.
	return listGroup(pgid)
}

// groupMembers reports whether a process other than its leader may belong
// to process group pgid: true unless its absence is sure (observeGroup). A
// supervisor keeps watching, and a stop keeps signalling, a group it could
// not observe, and never records it gone.
func groupMembers(pgid int) bool {
	members, sure := observeGroup(pgid)
	return members || !sure
}
