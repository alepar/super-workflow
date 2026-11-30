package bd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// Config configures the bd runtime.
type Config struct {
	// Bin is the bd executable, "bd" when empty.
	Bin string
	// Timeout bounds each call; wf.ToolTimeout when zero.
	Timeout time.Duration
}

// Runtime returns the wf.AdapterRuntime serving every op this package declares
// through the bd CLI with --json.
//
// Owns: bd argv, result normalisation into Issue and the prior-completion
// checks of the declared effects. Every call runs with the run workspace as
// its working directory, so the workspace's tracker is the one touched.
// Does not: journal, retry or route; or choose which labels scope or exclude
// ready work: ReadyIn passes them, and the deprecated Ready keeps its fixed
// legacy convention (legacyReadyExclude, the sp:<epic> label).
// Extend by: a new op is a case in each of Read, Apply and Check, plus its name
// in Ops.
func Runtime(cfg Config) wf.AdapterRuntime {
	if cfg.Bin == "" {
		cfg.Bin = "bd"
	}
	return runtime{bin: cfg.Bin, timeout: cfg.Timeout}
}

type runtime struct {
	bin     string
	timeout time.Duration
	stdin   []byte
	// sandbox runs every call with --sandbox: the run is a fork, and bd must
	// not sync it to a configured remote (EffectContext.Sandboxed).
	sandbox bool
	// write marks a mutating call so a transient diagnostic (lock contention,
	// bd's own timeout) returns wf.ErrUncertain rather than wf.ErrUnavailable.
	write bool
}

func (r runtime) withStdin(b []byte) runtime {
	r.stdin = b
	return r
}

// at is the runtime for one call of a run: sandboxed for a fork.
func (r runtime) at(ctx wf.EffectContext) runtime {
	r.sandbox = r.sandbox || ctx.Sandboxed
	return r
}

// ReadAt, ApplyAt and CheckAt are Read, Apply and Check for a call of a run.
func (r runtime) ReadAt(workspace string, ctx wf.EffectContext, d wf.ObservationDesc) (json.RawMessage, error) {
	return r.at(ctx).Read(workspace, d)
}

func (r runtime) ApplyAt(workspace string, ctx wf.EffectContext, e wf.ExternalEffect) (json.RawMessage, error) {
	return r.at(ctx).Apply(workspace, e)
}

func (r runtime) CheckAt(workspace string, ctx wf.EffectContext, e wf.ExternalEffect) (wf.EffectStatus, error) {
	st, _, err := r.CheckResultAt(workspace, ctx, e)
	return st, err
}

// CheckResultAt reports whether e already landed and, when it did, returns the
// bead JSON Apply would have returned so the Engine journals it on the "done"
// result.
func (r runtime) CheckResultAt(workspace string, ctx wf.EffectContext, e wf.ExternalEffect) (wf.EffectStatus, json.RawMessage, error) {
	return r.at(ctx).checkResult(workspace, e)
}

// metadataKey is a metadata key set_metadata accepts: a plain word, so the
// key=value argument always starts with the key, never with '-'.
var metadataKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (runtime) Ops() []string {
	return []string{"bd.ready", "bd.show", "bd.list", "bd.epic_close_eligible", "bd.create", "bd.update_status", "bd.set_metadata", "bd.dep_add", "bd.dep_add_batch", "bd.close", "bd.supersede"}
}

// runWrite invokes bd in workspace for a mutating call and returns its stdout.
// A transient diagnostic (lock contention, bd's own lock timeout) is returned as
// wf.ErrUncertain rather than wf.ErrUnavailable because the started write may
// have committed: the engine still retries on the Unavailable schedule, and
// asks Check before applying again.
func (r runtime) runWrite(workspace string, args ...string) ([]byte, error) {
	r.write = true
	return r.run(workspace, args...)
}

// run invokes bd in workspace and returns its stdout. For read-only calls, a
// transient diagnostic returns wf.ErrUnavailable; for mutating calls (runWrite),
// it returns wf.ErrUncertain.
func (r runtime) run(workspace string, args ...string) ([]byte, error) {
	// No process can receive a NUL byte; a value holding one (free text, an
	// id) is refused here, before any call, with the argument named.
	for _, a := range args {
		if err := sink.CheckArg(a); err != nil {
			return nil, fmt.Errorf("bd %s: argument %q: %w", args[0], a, err)
		}
	}
	// bd's first call under a fresh HOME prints a metrics notice that would
	// prefix every error the adapter quotes; metrics are off for the adapter.
	tool := wf.Tool{Bin: r.bin, Dir: workspace, Timeout: r.timeout, Stdin: r.stdin, Env: []string{"BD_DISABLE_METRICS=1"}}
	if r.sandbox {
		args = append([]string{"--sandbox"}, args...)
		// A sandboxed call runs with an empty environment but PATH and
		// HOME: it never sees bd's storage overrides (BEADS_DB, BD_*,
		// DOLT_*) or anything else that would point it elsewhere.
		for _, kv := range os.Environ() {
			if k, _, _ := strings.Cut(kv, "="); k != "PATH" && k != "HOME" {
				tool.UnsetEnv = append(tool.UnsetEnv, k)
			}
		}
	}
	tool.Args = args
	res, err := wf.RunTool(tool)
	if err != nil {
		return nil, err
	}
	if res.Exit != 0 {
		msg := strings.TrimSpace(res.Stderr + res.Stdout)
		if transient(diagnostic(res.Stdout, res.Stderr, args)) {
			sentinel := wf.ErrUnavailable
			if r.write {
				sentinel = wf.ErrUncertain
			}
			return nil, fmt.Errorf("%w: bd %s: exit %d: %s", sentinel, strings.Join(args, " "), res.Exit, msg)
		}
		return nil, fmt.Errorf("bd %s: exit %d: %s", strings.Join(args, " "), res.Exit, msg)
	}
	return []byte(res.Stdout), nil
}

// afterWrite reclassifies a transient unavailable error from a read-back or
// follow-up step that ran after a write already landed as wf.ErrUncertain, so
// the engine never records a started write as "never ran".
func afterWrite(err error) error {
	if errors.Is(err, wf.ErrUnavailable) {
		return fmt.Errorf("%w: %v", wf.ErrUncertain, err)
	}
	return err
}

// transientFailure matches a bd failure that passes on its own: a timeout or
// contention for a lock or database another process holds. A bare "lock" is
// not enough: a lock file that cannot be created is permanent.
var transientFailure = regexp.MustCompile(`(?i)timed out|database is locked|lock held|lock acquisition timeout|resource busy|database is busy`)

// permanentFailure matches a failure that does not pass on its own even when
// it mentions a lock: permissions and paths. It takes precedence.
var permanentFailure = regexp.MustCompile(`(?i)permission denied|no such file|read-only file system`)

// transient reports whether a failed call's diagnostic is a transient
// failure, returned as wf.ErrUnavailable so the engine backs off and reads
// again.
func transient(diag string) bool {
	return transientFailure.MatchString(diag) && !permanentFailure.MatchString(diag)
}

// diagnostic is bd's own statement of why a call failed, without the call's
// inputs or bd's hints, so neither can make a failure look transient (an id
// "timed out" that is not found is a permanent failure). With --json bd
// reports it as the "error" field of a JSON object on stdout; otherwise it is
// stderr less its Hint: lines. Every argument of the call is cut out of it
// where it stands as a whole token (cutToken), so a short argument ("a")
// never erases part of a word.
func diagnostic(stdout, stderr string, args []string) string {
	var out struct{ Error string }
	diag := ""
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &out) == nil && out.Error != "" {
		diag = out.Error
	} else {
		var lines []string
		for _, l := range strings.Split(stderr, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "Hint:") {
				lines = append(lines, l)
			}
		}
		diag = strings.Join(lines, "\n")
	}
	for _, a := range args {
		diag = cutToken(diag, a)
	}
	return diag
}

// cutToken removes each occurrence of tok in s that stands as a whole token:
// the byte before and the byte after it in s, where there is one, are not
// word bytes. Both are judged in s itself, never in a remainder, so a match
// that is not whole cannot make the next one look as if it stood at a
// boundary. It works on bytes, not a pattern built from tok, so an argument
// of any content (invalid UTF-8 included) cannot make it fail.
func cutToken(s, tok string) string {
	if tok == "" {
		return s
	}
	var b strings.Builder
	last := 0 // s[:last] is written or cut
	for from := 0; ; {
		j := strings.Index(s[from:], tok)
		if j < 0 {
			b.WriteString(s[last:])
			return b.String()
		}
		i, end := from+j, from+j+len(tok)
		if (i == 0 || !wordByte(s[i-1])) && (end == len(s) || !wordByte(s[end])) {
			b.WriteString(s[last:i])
			last, from = end, end
		} else {
			from = i + 1
		}
	}
}

// wordByte reports a byte that continues a token: the ones an id, a label or
// a key is made of.
func wordByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("_.:-", c) >= 0
}

// rawIssue is bd's lower-snake JSON shape for a bead.
type rawIssue struct {
	ID           string          `json:"id"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	IssueType    string          `json:"issue_type"`
	Status       string          `json:"status"`
	Priority     int             `json:"priority"`
	Labels       []string        `json:"labels"`
	Parent       string          `json:"parent"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	Dependencies []struct {
		ID   string `json:"id"`
		Type string `json:"dependency_type"`
	} `json:"dependencies"`
}

func (r rawIssue) issue() Issue {
	return Issue{ID: r.ID, Title: r.Title, Description: r.Description, Type: r.IssueType,
		Status: Status(r.Status), Priority: r.Priority, Labels: r.Labels, Parent: r.Parent, Metadata: emptyMetadata(r.Metadata)}
}

// beads decodes a bd JSON array of beads.
func beads(out []byte) ([]rawIssue, error) {
	var v []rawIssue
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("decode bd output: %w", err)
	}
	return v, nil
}

func (r runtime) show(workspace, id string) (rawIssue, error) {
	out, err := r.run(workspace, "show", "--json", "--", id)
	if err != nil {
		return rawIssue{}, err
	}
	v, err := beads(out)
	if err != nil {
		return rawIssue{}, err
	}
	if len(v) != 1 {
		return rawIssue{}, fmt.Errorf("bd show %s returned %d beads", id, len(v))
	}
	return v[0], nil
}

func issues(v []rawIssue) []Issue {
	out := make([]Issue, 0, len(v))
	for _, x := range v {
		out = append(out, x.issue())
	}
	return out
}

// jsonText is s as the journal delivers it: invalid UTF-8 (which bd's store
// refuses) is what a JSON round trip makes of it, so a first apply and a
// replay send bd the same text. issueArg does the same for an Issue.
func jsonText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	b, _ := json.Marshal(s)
	var out string
	_ = json.Unmarshal(b, &out)
	return out
}

// argStr is arg k as text (jsonText).
func argStr(args map[string]any, k string) string {
	switch v := args[k].(type) {
	case nil:
		return ""
	case string:
		return jsonText(v)
	default:
		return fmt.Sprint(v)
	}
}

// keyID is the effect's key as text (jsonText).
func keyID(e wf.ExternalEffect) string { return jsonText(e.KeyID()) }

// issueArg reads the "issue" arg, which is an Issue in process and a decoded
// map after a journal round trip.
func issueArg(args map[string]any) (Issue, error) {
	b, err := json.Marshal(args["issue"])
	if err != nil {
		return Issue{}, err
	}
	var is Issue
	if err := json.Unmarshal(b, &is); err != nil {
		return Issue{}, fmt.Errorf("decode issue arg: %w", err)
	}
	return is, nil
}

// keyLabel is the label a created bead is stamped with: "key:" and the key
// (it can hold a title) as a sink.Label, which encodes what bd's CSV label
// parsing would split, unquote or trim. bd caps a label at 255 characters,
// so a key whose encoded label would pass maxKeyLabel is replaced by the
// SHA-256 of the key; Apply and Check share this derivation. A key holding
// a NUL byte is refused.
func keyLabel(e wf.ExternalEffect) (sink.Label, error) {
	l, err := sink.NewLabel("key:" + keyID(e))
	if err != nil {
		return sink.Label{}, fmt.Errorf("bd: key label for %q: %w", keyID(e), err)
	}
	if len(l.String()) > maxKeyLabel {
		return sink.MustLabel(hashedKeyLabel(e)), nil
	}
	return l, nil
}

// hashedKeyLabel is the bounded key label: hex holds nothing a label encodes.
// It hashes keyID(e), the key as valid UTF-8 (invalid bytes as U+FFFD, the
// form a journal round trip gives), so a first apply and a replay agree.
func hashedKeyLabel(e wf.ExternalEffect) string {
	sum := sha256.Sum256([]byte(keyID(e)))
	return "key:sha256-" + hex.EncodeToString(sum[:])
}

// legacyKeyLabel is the key label before sink.Label: only a comma, a double
// quote, CR and LF were encoded, so a key holding % or ending in whitespace
// was stamped differently. Check also looks a bead up by it where that is
// unambiguous (legacyKeyLookup), so such a create made before the change is
// found and not filed twice.
func legacyKeyLabel(e wf.ExternalEffect) string {
	l := "key:" + legacyLabelEscaper.Replace(keyID(e))
	if len(l) > maxKeyLabel {
		return hashedKeyLabel(e)
	}
	return l
}

var legacyLabelEscaper = strings.NewReplacer(",", "%2C", `"`, "%22", "\r", "%0D", "\n", "%0A")

// legacyKeyLookup is the legacy label Check also looks a create up by, and
// false when there is none to consult: the legacy label is the current
// label, or a bead carrying it may be another key's. That is so in three
// cases:
//   - bd trimmed it: key "x\t" was stamped key:x, the stamp of key "x";
//   - it holds a sequence the old escaper wrote (%2C %22 %0D %0A), so two
//     old keys share it: "a,%" and "a%2C%" were both stamped key:a%2C%;
//   - it is the current label of another key: key "a%2cb"'s legacy label
//     key:a%2cb is not, but key "100%25"'s legacy label key:100%25 is the
//     current label of key "100%".
//
// A legacy label with a stray % (key:100% done) is none of these: a
// current label never holds one, and the old escaper wrote none, so it is
// consulted. A match in an ambiguous case could make Check skip a create
// that never happened; not looking costs at most a duplicate bead for such
// a create in flight across the change.
func legacyKeyLookup(e wf.ExternalEffect, current string) (string, bool) {
	l := legacyKeyLabel(e)
	if l == current || strings.TrimRightFunc(l, unicode.IsSpace) != l {
		return "", false
	}
	for _, seq := range []string{"%2C", "%22", "%0D", "%0A"} {
		if strings.Contains(l, seq) {
			return "", false
		}
	}
	if d, err := url.PathUnescape(l); err == nil && d != "key:"+keyID(e) {
		if other, err := sink.NewLabel(d); err == nil && other.String() == l {
			return "", false
		}
	}
	return l, true
}

// label is v as one bd label, refused when empty or holding a NUL byte.
func label(v string) (string, error) {
	l, err := sink.NewLabel(v)
	if err != nil {
		return "", fmt.Errorf("bd: label %q: %w", v, err)
	}
	return l.String(), nil
}

// labelList is the labels in v as one bd label-list value, each encoded by
// sink.NewLabel. v is the exclude_labels arg: a list, or (as ReadyIn records
// labels holding no comma, and the deprecated Ready its fixed exclusion) one
// comma-separated string.
func labelList(v any) (string, error) {
	var vals []string
	switch x := v.(type) {
	case string:
		vals = strings.Split(x, ",")
	case []string:
		vals = x
	case []any:
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return "", fmt.Errorf("bd: label %v is not a string", e)
			}
			vals = append(vals, s)
		}
	default:
		return "", fmt.Errorf("bd: labels %v are not a list", v)
	}
	ls := make([]sink.Label, 0, len(vals))
	for _, s := range vals {
		s = jsonText(s)
		l, err := sink.NewLabel(s)
		if err != nil {
			return "", fmt.Errorf("bd: label %q: %w", s, err)
		}
		ls = append(ls, l)
	}
	return sink.Labels(ls...), nil
}

// metadataValue is v as bd update --set-metadata k=v stored it (bd 1.3.1),
// the path set_metadata replaced, so a reader sees the same types: the
// exact words true, false and null, and a JSON number (JSON whitespace
// around it allowed), are stored typed; anything else is the string v.
func metadataValue(v string) any {
	switch v {
	case "true", "false", "null":
		return json.RawMessage(v)
	}
	var f float64
	if t := strings.Trim(v, " \t\r\n"); t != "null" && json.Unmarshal([]byte(v), &f) == nil {
		return json.RawMessage(t)
	}
	return v
}

// maxKeyLabel stays under bd's 255-character label limit.
const maxKeyLabel = 200

const readyLimit = 500

// legacyReadyExclude is the exclusion the deprecated Ready descriptor (args
// "epic") always applied. It is kept so a recorded Ready read means the same.
const legacyReadyExclude = "blocker,sp:review,sp:gate,human-gate,human"

func (r runtime) Read(workspace string, d wf.ObservationDesc) (json.RawMessage, error) {
	switch d.Op {
	case "ready":
		if _, legacy := d.Args["epic"]; legacy {
			label := ""
			if epic := argStr(d.Args, "epic"); epic != "" {
				label = "sp:" + epic
			}
			return r.ready(workspace, label, legacyReadyExclude)
		}
		return r.ready(workspace, argStr(d.Args, "label"), d.Args["exclude_labels"])
	case "show":
		b, err := r.show(workspace, argStr(d.Args, "id"))
		if err != nil {
			return nil, err
		}
		return json.Marshal(b.issue())
	case "list":
		l, err := label(argStr(d.Args, "label"))
		if err != nil {
			return nil, err
		}
		out, err := r.run(workspace, "list", "--label", l, "--all", "--limit", "0", "--json")
		if err != nil {
			return nil, err
		}
		v, err := beads(out)
		if err != nil {
			return nil, err
		}
		return json.Marshal(issues(v))
	case "epic_close_eligible":
		// --dry-run is load-bearing: without it bd closes the epics it lists.
		out, err := r.run(workspace, "epic", "close-eligible", "--dry-run", "--json")
		if err != nil {
			return nil, err
		}
		return closeEligible(out, argStr(d.Args, "epic"))
	}
	return nil, fmt.Errorf("bd: unknown read op %q", d.Op)
}

// ready returns the claimable work carrying scope (all of it when empty) and
// none of the exclude labels (labelList; none when nil), widening the limit
// while the result fills it. Each label is encoded as it was when stamped.
func (r runtime) ready(workspace, scope string, exclude any) (json.RawMessage, error) {
	var base []string
	if exclude != nil {
		ex, err := labelList(exclude)
		if err != nil {
			return nil, err
		}
		base = append(base, "--exclude-label", ex)
	}
	if scope != "" {
		l, err := label(scope)
		if err != nil {
			return nil, err
		}
		base = append(base, "--label", l)
	}
	limit := readyLimit
	for attempt := 0; ; attempt++ {
		args := append([]string{"ready", "--exclude-type=epic,gate"}, base...)
		out, err := r.run(workspace, append(args, "--limit", fmt.Sprint(limit), "--json")...)
		if err != nil {
			return nil, err
		}
		v, err := beads(out)
		if err != nil {
			return nil, err
		}
		if len(v) < limit || attempt == 3 {
			return json.Marshal(issues(v))
		}
		limit *= 2
	}
}

// closeEligible extracts the ids of fully-closed epics, restricted to epic's
// tree when epic is set.
func closeEligible(out []byte, epic string) (json.RawMessage, error) {
	// With nothing eligible bd prints a summary object, not an array.
	if bytes.HasPrefix(bytes.TrimSpace(out), []byte("{")) {
		return json.Marshal([]string{})
	}
	var v []struct {
		Epic struct {
			ID string `json:"id"`
		} `json:"epic"`
		Eligible bool `json:"eligible_for_close"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("decode bd output: %w", err)
	}
	ids := []string{}
	for _, x := range v {
		if x.Eligible && (epic == "" || x.Epic.ID == epic || strings.HasPrefix(x.Epic.ID, epic+".")) {
			ids = append(ids, x.Epic.ID)
		}
	}
	return json.Marshal(ids)
}

func (r runtime) Apply(workspace string, e wf.ExternalEffect) (json.RawMessage, error) {
	switch e.Op {
	case "create":
		is, err := issueArg(e.Args)
		if err != nil {
			return nil, err
		}
		return r.create(workspace, e, is)
	case "set_metadata":
		id := argStr(e.Args, "id")
		fields, _ := e.Args["fields"].(map[string]any)
		md := make(map[string]any, len(fields))
		for k, v := range fields {
			if !metadataKey.MatchString(k) {
				return nil, fmt.Errorf("bd set_metadata: key %q is not a plain word", k)
			}
			s, _ := v.(string)
			md[k] = metadataValue(s)
		}
		// --metadata merges a JSON object (keys sorted by encoding/json) into
		// the bead's metadata and keeps each string exactly; --set-metadata
		// k=v rewrites a CRLF in the value as LF.
		obj, err := json.Marshal(md)
		if err != nil {
			return nil, err
		}
		if _, err := r.runWrite(workspace, "update", "--metadata", string(obj), "--json", "--", id); err != nil {
			return nil, err
		}
		b, err := r.show(workspace, id)
		if err != nil {
			return nil, afterWrite(err)
		}
		return json.Marshal(b.issue())
	case "update_status":
		id, status := argStr(e.Args, "id"), argStr(e.Args, "status")
		b, err := r.show(workspace, id)
		if err != nil {
			return nil, err
		}
		if b.Status != status {
			if _, err := r.runWrite(workspace, "update", "--status", status, "--json", "--", id); err != nil {
				return nil, err
			}
			b.Status = status
		}
		return json.Marshal(b.issue())
	case "close":
		id := argStr(e.Args, "id")
		b, err := r.show(workspace, id)
		if err != nil {
			return nil, err
		}
		if b.Status != string(Closed) {
			if _, err := r.runWrite(workspace, "close", "--reason", argStr(e.Args, "reason"), "--json", "--", id); err != nil {
				return nil, err
			}
			b.Status = string(Closed)
		}
		return json.Marshal(b.issue())
	case "dep_add":
		return r.depAdd(workspace, e)
	case "dep_add_batch":
		return r.depAddBatch(workspace, e)
	case "supersede":
		b, done, err := r.supersedeState(workspace, e)
		if err != nil {
			return nil, err
		}
		wrote := false
		if !done {
			// bd refuses the supersedes edge while another dependency links
			// old to new. A blocks edge (from wiring the pair) is obsolete
			// once old is superseded, so it is removed first; any other type
			// carries meaning (provenance, hierarchy) and is never deleted.
			for _, d := range b.Dependencies {
				if d.ID != argStr(e.Args, "new") || d.Type == "supersedes" {
					continue
				}
				if d.Type != "blocks" {
					return nil, fmt.Errorf("bd supersede: %s already depends on %s with type %q; superseding would replace that link, so it is refused", argStr(e.Args, "old"), d.ID, d.Type)
				}
				if _, err := r.runWrite(workspace, "dep", "remove", "--", argStr(e.Args, "old"), argStr(e.Args, "new")); err != nil {
					return nil, err
				}
				wrote = true
			}
			if _, err := r.runWrite(workspace, "supersede", "--with", argStr(e.Args, "new"), "--", argStr(e.Args, "old")); err != nil {
				if wrote {
					return nil, afterWrite(err)
				}
				return nil, err
			}
			wrote = true
			b, done, err = r.supersedeState(workspace, e)
			if err != nil {
				return nil, afterWrite(err)
			}
			if !done {
				return nil, fmt.Errorf("bd supersede: replacement not confirmed")
			}
		}
		if err := r.repointDependents(workspace, argStr(e.Args, "old"), argStr(e.Args, "new"), wrote); err != nil {
			return nil, err
		}
		return json.Marshal(b.issue())
	}
	return nil, fmt.Errorf("bd: unknown effect op %q", e.Op)
}

// create files the bead with the I3 triple and the key label. The title goes
// as --title=: bd refuses a positional title that starts with '-', even
// after "--".
func (r runtime) create(workspace string, e wf.ExternalEffect, is Issue) (json.RawMessage, error) {
	args := []string{"create", "--title=" + is.Title, "--json"}
	if is.Type != "" {
		args = append(args, "--type", is.Type)
	}
	if is.Description != "" {
		args = append(args, "--description", is.Description)
	}
	if is.Priority > 0 {
		args = append(args, "--priority", fmt.Sprint(is.Priority))
	}
	vals := append([]string(nil), is.Labels...)
	if is.RootLabel != "" {
		vals = append(vals, is.RootLabel)
	}
	labels := make([]sink.Label, 0, len(vals)+1)
	for _, v := range vals {
		l, err := sink.NewLabel(v)
		if err != nil {
			return nil, fmt.Errorf("bd create: label %q: %w", v, err)
		}
		labels = append(labels, l)
	}
	if e.KeyID() != "" {
		k, err := keyLabel(e)
		if err != nil {
			return nil, err
		}
		labels = append(labels, k)
	}
	if len(labels) > 0 {
		args = append(args, "--labels", sink.Labels(labels...))
	}
	if is.Parent != "" {
		args = append(args, "--parent", is.Parent)
	}
	if is.NoInheritLabels {
		args = append(args, "--no-inherit-labels")
	}
	if len(is.Metadata) != 0 {
		md, err := metadataObject(is.Metadata)
		if err != nil {
			return nil, fmt.Errorf("bd create: %w", err)
		}
		// One argv element after its flag: never read as an option.
		args = append(args, "--metadata", string(md))
	}
	out, err := r.runWrite(workspace, args...)
	if err != nil {
		return nil, err
	}
	var b rawIssue
	if err := json.Unmarshal(out, &b); err != nil {
		return nil, fmt.Errorf("decode bd output: %w", err)
	}
	if b.Parent == "" {
		b.Parent = is.Parent
	}
	return json.Marshal(b.issue())
}

// depAdd records dependent blocked by blocker, then the reason line on the
// dependent's description (bd dep add has no reason flag).
func (r runtime) depAdd(workspace string, e wf.ExternalEffect) (json.RawMessage, error) {
	dependent, blocker, reason := argStr(e.Args, "dependent"), argStr(e.Args, "blocker"), argStr(e.Args, "reason")
	b, err := r.show(workspace, dependent)
	if err != nil {
		return nil, err
	}
	wrote := false
	if !blocks(b, blocker) {
		if _, err := r.runWrite(workspace, "dep", "add", "--", dependent, blocker); err != nil {
			return nil, err
		}
		wrote = true
	}
	if reason != "" && !hasReason(b.Description, reason) {
		desc := reason
		if b.Description != "" {
			desc = strings.TrimRight(b.Description, "\n") + "\n" + reason
		}
		if _, err := r.runWrite(workspace, "update", "--description", desc, "--json", "--", dependent); err != nil {
			if wrote {
				return nil, afterWrite(err)
			}
			return nil, err
		}
		wrote = true
	}
	b, err = r.show(workspace, dependent)
	if err != nil {
		if wrote {
			return nil, afterWrite(err)
		}
		return nil, err
	}
	return json.Marshal(b.issue())
}

func blockersArg(args map[string]any) ([]Blocker, error) {
	raw, ok := args["blockers"]
	if !ok || raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encode blockers arg: %w", err)
	}
	var out []Blocker
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode blockers arg: %w", err)
	}
	for i := range out {
		out[i].ID = jsonText(out[i].ID)
		out[i].Reason = jsonText(out[i].Reason)
	}
	return out, nil
}

// depAddBatch wires all missing blockers on dependent in one bulk
// `bd dep add --file - --no-cycle-check` call (which still runs a single
// whole-graph cycle check before commit), then appends all missing reason
// lines in one `bd update --description` call.
func (r runtime) depAddBatch(workspace string, e wf.ExternalEffect) (json.RawMessage, error) {
	dependent := argStr(e.Args, "dependent")
	blockers, err := blockersArg(e.Args)
	if err != nil {
		return nil, err
	}
	if dependent == "" {
		return nil, fmt.Errorf("bd dep_add_batch: empty dependent")
	}
	if err := sink.CheckArg(dependent); err != nil {
		return nil, fmt.Errorf("bd dep_add_batch: dependent %q: %w", dependent, err)
	}
	for _, bl := range blockers {
		if bl.ID == "" {
			return nil, fmt.Errorf("bd dep_add_batch: empty blocker id")
		}
		if err := sink.CheckArg(bl.ID); err != nil {
			return nil, fmt.Errorf("bd dep_add_batch: blocker %q: %w", bl.ID, err)
		}
		if err := sink.CheckArg(bl.Reason); err != nil {
			return nil, fmt.Errorf("bd dep_add_batch: reason %q: %w", bl.Reason, err)
		}
	}
	b, err := r.show(workspace, dependent)
	if err != nil {
		return nil, err
	}
	var jsonl bytes.Buffer
	seen := map[string]bool{}
	for _, bl := range blockers {
		if seen[bl.ID] || blocks(b, bl.ID) {
			continue
		}
		seen[bl.ID] = true
		line, err := json.Marshal(struct {
			From string `json:"from"`
			To   string `json:"to"`
			Type string `json:"type"`
		}{From: dependent, To: bl.ID, Type: "blocks"})
		if err != nil {
			return nil, err
		}
		jsonl.Write(line)
		jsonl.WriteByte('\n')
	}
	wrote := false
	if jsonl.Len() > 0 {
		if _, err := r.withStdin(jsonl.Bytes()).runWrite(workspace, "dep", "add", "--file", "-", "--no-cycle-check"); err != nil {
			return nil, err
		}
		wrote = true
	}
	desc := b.Description
	descChanged := false
	for _, bl := range blockers {
		if bl.Reason == "" || hasReason(desc, bl.Reason) {
			continue
		}
		if desc != "" {
			desc = strings.TrimRight(desc, "\n") + "\n" + bl.Reason
		} else {
			desc = bl.Reason
		}
		descChanged = true
	}
	if descChanged {
		if _, err := r.runWrite(workspace, "update", "--description", desc, "--json", "--", dependent); err != nil {
			if wrote {
				return nil, afterWrite(err)
			}
			return nil, err
		}
		wrote = true
	}
	b, err = r.show(workspace, dependent)
	if err != nil {
		if wrote {
			return nil, afterWrite(err)
		}
		return nil, err
	}
	return json.Marshal(b.issue())
}

func blocks(b rawIssue, blocker string) bool {
	for _, d := range b.Dependencies {
		if d.ID == blocker && d.Type != "parent-child" {
			return true
		}
	}
	return false
}

// hasReason reports whether text holds reason as whole lines: the reason's
// lines, consecutive and each compared without its surrounding space. A
// multi-line reason is compared as one block, so a replay that finds it
// already recorded does not append it again.
func hasReason(text, reason string) bool {
	want := strings.Split(strings.TrimSpace(reason), "\n")
	have := strings.Split(text, "\n")
	for i := 0; i+len(want) <= len(have); i++ {
		match := true
		for j, w := range want {
			if strings.TrimSpace(have[i+j]) != strings.TrimSpace(w) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// Check answers from a read of the tracker; a failed read is EffectUnknown.
func (r runtime) Check(workspace string, e wf.ExternalEffect) (wf.EffectStatus, error) {
	st, _, err := r.checkResult(workspace, e)
	return st, err
}

func (r runtime) checkResult(workspace string, e wf.ExternalEffect) (wf.EffectStatus, json.RawMessage, error) {
	doneWith := func(ok bool, b rawIssue) (wf.EffectStatus, json.RawMessage, error) {
		if !ok {
			return wf.EffectNotDone, nil, nil
		}
		res, err := json.Marshal(b.issue())
		if err != nil {
			return wf.EffectUnknown, nil, err
		}
		return wf.EffectDone, res, nil
	}
	switch e.Op {
	case "supersede":
		b, done, err := r.supersedeState(workspace, e)
		if err != nil {
			return wf.EffectUnknown, nil, err
		}
		if !done {
			return wf.EffectNotDone, nil, nil
		}
		// Done also takes the dependents moved onto the replacement.
		deps, err := r.blockingDependents(workspace, argStr(e.Args, "old"), argStr(e.Args, "new"))
		if err != nil {
			return wf.EffectUnknown, nil, err
		}
		return doneWith(len(deps) == 0, b)
	case "create":
		if e.KeyID() == "" {
			return wf.EffectUnknown, nil, nil
		}
		is, err := issueArg(e.Args)
		if err != nil {
			return wf.EffectUnknown, nil, err
		}
		// Each spelling the key may have been stamped with (KeyIDs: before
		// part escaping too), each with its label and legacy label.
		var labels []string
		for _, id := range e.KeyIDs() {
			ek := e
			ek.Key = wf.KeyOf(id) // one part: the key as it is spelled
			l, err := keyLabel(ek)
			if err != nil {
				return wf.EffectUnknown, nil, err
			}
			labels = append(labels, l.String())
			if legacy, ok := legacyKeyLookup(ek, l.String()); ok {
				labels = append(labels, legacy)
			}
		}
		for _, l := range labels {
			out, err := r.run(workspace, "list", "--label", l, "--all", "--limit", "0", "--json")
			if err != nil {
				return wf.EffectUnknown, nil, err
			}
			v, err := beads(out)
			if err != nil {
				return wf.EffectUnknown, nil, err
			}
			for _, x := range v {
				if x.Title == is.Title && (is.Parent == "" || x.Parent == is.Parent) {
					// A bead under the key and title holds the metadata it
					// was created with; other metadata is not this effect's
					// result, and refiling would duplicate it: uncertain.
					if len(is.Metadata) != 0 {
						if ok, err := metadataHolds(x.Metadata, is.Metadata); err != nil || !ok {
							return wf.EffectUnknown, nil, fmt.Errorf("bd create: %s has the key and title but not the metadata it was created with", x.ID)
						}
					}
					if x.Parent == "" {
						x.Parent = is.Parent
					}
					return doneWith(true, x)
				}
			}
		}
		return wf.EffectNotDone, nil, nil
	case "set_metadata":
		// Rewriting the same values is harmless: recovery applies it again.
		return wf.EffectNotDone, nil, nil
	case "update_status", "close", "dep_add", "dep_add_batch":
		id := argStr(e.Args, "id")
		if e.Op == "dep_add" || e.Op == "dep_add_batch" {
			id = argStr(e.Args, "dependent")
		}
		b, err := r.show(workspace, id)
		if err != nil {
			return wf.EffectUnknown, nil, err
		}
		switch e.Op {
		case "update_status":
			return doneWith(b.Status == argStr(e.Args, "status"), b)
		case "close":
			return doneWith(b.Status == string(Closed), b)
		case "dep_add_batch":
			blockers, err := blockersArg(e.Args)
			if err != nil {
				return wf.EffectUnknown, nil, err
			}
			for _, bl := range blockers {
				if !blocks(b, bl.ID) || (bl.Reason != "" && !hasReason(b.Description, bl.Reason)) {
					return wf.EffectNotDone, nil, nil
				}
			}
			return doneWith(true, b)
		}
		// An edge without its reason line is not done: recovery re-applies
		// the idempotent depAdd.
		reason := argStr(e.Args, "reason")
		return doneWith(blocks(b, argStr(e.Args, "blocker")) && (reason == "" || hasReason(b.Description, reason)), b)
	}
	return wf.EffectUnknown, nil, fmt.Errorf("bd: unknown effect op %q", e.Op)
}

// blockingDependents are the open beads blocked on id (bd dep list
// --direction=up -t blocks), the replacement itself excluded. A closed
// dependent (one superseded earlier, often onto the same replacement) carries
// no work: it is neither moved nor waited for.
func (r runtime) blockingDependents(workspace, id, except string) ([]string, error) {
	out, err := r.run(workspace, "dep", "list", "--direction=up", "-t", "blocks", "--json", "--", id)
	if err != nil {
		return nil, err
	}
	var deps []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(out, &deps); err != nil {
		return nil, fmt.Errorf("bd dep list %s: %w", id, err)
	}
	var ids []string
	for _, d := range deps {
		if d.ID != "" && d.ID != except && d.Status != string(Closed) {
			ids = append(ids, d.ID)
		}
	}
	return ids, nil
}

// repointDependents moves every bead blocked on oldID onto newID (item 85): the
// edge to the replacement is added before the edge to the closed bead is
// removed, so a dependent is never unblocked in between. Both bd commands are
// idempotent, so a replay after a crash finishes the move.
func (r runtime) repointDependents(workspace, oldID, newID string, wrote bool) error {
	deps, err := r.blockingDependents(workspace, oldID, newID)
	if err != nil {
		if wrote {
			return afterWrite(err)
		}
		return err
	}
	for _, d := range deps {
		// bd refuses the edge when it would make a cycle (the replacement
		// already waits on d) or when d is the replacement's parent. Then d
		// cannot wait on the replacement at all; it still leaves the closed
		// bead, which no longer stands for any work.
		if _, err := r.runWrite(workspace, "dep", "add", "--", d, newID); err != nil && !edgeRefused(err) {
			if wrote {
				return afterWrite(err)
			}
			return err
		}
		wrote = true
		if _, err := r.runWrite(workspace, "dep", "remove", "--", d, oldID); err != nil {
			return afterWrite(err)
		}
	}
	return nil
}

// edgeRefused reports a bd dep add that bd refused for the graph's sake (a
// cycle, a parent-child deadlock), not because bd failed.
func edgeRefused(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "would create a cycle") || strings.Contains(msg, "already a child of")
}

// supersedeState uses bd show's outgoing supersedes edge (old -> replacement).
// Both identities must match exactly: a closed status alone proves nothing.
func (r runtime) supersedeState(workspace string, e wf.ExternalEffect) (rawIssue, bool, error) {
	oldID, newID := argStr(e.Args, "old"), argStr(e.Args, "new")
	for _, id := range []string{oldID, newID} {
		if id == "" || strings.TrimSpace(id) != id || strings.HasPrefix(id, "-") {
			return rawIssue{}, false, fmt.Errorf("bd supersede: invalid issue ID %q", id)
		}
	}
	if oldID == newID {
		return rawIssue{}, false, fmt.Errorf("bd supersede: issue cannot replace itself")
	}
	old, err := r.show(workspace, oldID)
	if err != nil {
		return rawIssue{}, false, err
	}
	if old.ID != oldID {
		return rawIssue{}, false, fmt.Errorf("bd supersede: expected issue %q, got %q", oldID, old.ID)
	}
	target, err := r.show(workspace, newID)
	if err != nil {
		return rawIssue{}, false, err
	}
	if target.ID != newID {
		return rawIssue{}, false, fmt.Errorf("bd supersede: expected replacement %q, got %q", newID, target.ID)
	}
	linked := false
	for _, d := range old.Dependencies {
		if d.Type != "supersedes" {
			continue
		}
		if d.ID != newID {
			return rawIssue{}, false, fmt.Errorf("bd supersede: conflicting or invalid replacement %q", d.ID)
		}
		linked = true
	}
	return old, linked && old.Status == string(Closed), nil
}

// metadataObject is raw as a compact JSON object, or an error when it is not
// one: bd stores an object, and a scalar or array would be refused or
// misread by it.
func metadataObject(raw json.RawMessage) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("metadata is not a JSON object")
	}
	return json.Marshal(obj)
}

// metadataHolds reports whether have holds every field of want with an equal
// JSON value (bd may add fields of its own).
func metadataHolds(have, want json.RawMessage) (bool, error) {
	var h, w map[string]any
	if err := json.Unmarshal(want, &w); err != nil {
		return false, err
	}
	if len(have) == 0 {
		return len(w) == 0, nil
	}
	if err := json.Unmarshal(have, &h); err != nil {
		return false, nil
	}
	for k, v := range w {
		hv, ok := h[k]
		if !ok || !reflect.DeepEqual(hv, v) {
			return false, nil
		}
	}
	return true, nil
}

// emptyMetadata is raw, or nothing for bd's empty or null metadata.
func emptyMetadata(raw json.RawMessage) json.RawMessage {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "{}":
		return nil
	}
	return raw
}
