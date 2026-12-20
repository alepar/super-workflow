package harness

import (
	"strings"
	"testing"
)

func TestPiResumeNoteNamesTheDirectoryAndTheFallback(t *testing.T) {
	got := For("pi").Coordinator().ResumeNote
	if got == "" {
		t.Fatal("pi does not supply Coordinator().ResumeNote")
	}
	for _, want := range []string{"own working directory", "new session", "restart"} {
		if !strings.Contains(got, want) {
			t.Errorf("ResumeNote = %q, want it to say %q", got, want)
		}
	}
	if strings.Contains(got, "\n") {
		t.Errorf("ResumeNote = %q, want one line", got)
	}
	for _, h := range []string{"claude", "generic"} {
		if For(h).Coordinator().ResumeNote != "" {
			t.Errorf("%s must not set Coordinator().ResumeNote", h)
		}
	}
}
