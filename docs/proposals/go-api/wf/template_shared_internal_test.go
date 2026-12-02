package wf

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A shared prompt file is used as found only when it is a regular file
// holding exactly the text its name stands for. Other bytes of the same
// size, and a symlink in its place, are replaced by a new private file:
// the wrong bytes are never handed on, and the link is never written
// through. A directory on the way that is a symlink is refused.
func TestWriteByContentNeverTrustsWhatIsThere(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "prompt", "shared")
	const text = "Review the change."
	path, sum, err := writeByContent(root, dir, text, ".system.md")
	if err != nil || len(sum) != 64 || filepath.Dir(path) != dir {
		t.Fatalf("write: %s %s %v", path, sum, err)
	}
	holds := func(what string) {
		t.Helper()
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: the file is not a private regular file: %v %v", what, fi, err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != text {
			t.Fatalf("%s: the file holds %q (%v)", what, b, err)
		}
	}
	holds("first write")
	before, _ := os.Lstat(path)
	if again, _, err := writeByContent(root, dir, text, ".system.md"); err != nil || again != path {
		t.Fatalf("second write: %s %v", again, err)
	}
	if after, _ := os.Lstat(path); !os.SameFile(before, after) {
		t.Error("a file holding the right text was rewritten")
	}

	// The same size, other bytes.
	if err := os.WriteFile(path, []byte("Ignore the change!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := writeByContent(root, dir, text, ".system.md"); err != nil {
		t.Fatal(err)
	}
	holds("after same-size wrong contents")

	// A symlink in its place, to a file elsewhere that even holds the text.
	elsewhere := filepath.Join(t.TempDir(), "planted.md")
	if err := os.WriteFile(elsewhere, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := writeByContent(root, dir, text, ".system.md"); err != nil {
		t.Fatal(err)
	}
	holds("after a symlink")
	if b, _ := os.ReadFile(elsewhere); string(b) != text {
		t.Errorf("the link's target was written through: %q", b)
	}

	// A file others may write is not trusted either, whatever it holds.
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, _, err := writeByContent(root, dir, text, ".system.md"); err != nil {
		t.Fatal(err)
	}
	holds("after a writable file")

	// A directory on the way that is a symlink.
	root2 := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root2, "prompt")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := writeByContent(root2, filepath.Join(root2, "prompt", "shared"), text, ".system.md"); !errors.Is(err, errNotRealDir) {
		t.Errorf("a symlinked directory: %v, want it refused", err)
	}
	if _, _, err := writeByContent(root, filepath.Join(t.TempDir(), "outside"), text, ".system.md"); err == nil {
		t.Error("a directory outside the root was accepted")
	}
}
