package wf

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// OutputEntry is one flattened output record emitted by a workflow run:
// an accepted state output ("accepted"), an artifact from an accepted
// submission ("artifact"), or a settled child result ("yield").
type OutputEntry struct {
	Seq      int64           `json:"seq"`
	Key      string          `json:"key"`
	Kind     string          `json:"kind"`
	Def      string          `json:"def,omitempty"`
	State    string          `json:"state,omitempty"`
	Instance string          `json:"instance,omitempty"`
	Visit    int             `json:"visit,omitempty"`
	Hash     string          `json:"hash,omitempty"`
	Path     string          `json:"path,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
	Computed bool            `json:"computed,omitempty"`
	Outcome  Outcome         `json:"outcome,omitempty"`
}

// OutputsReport is the unified, sequence-ordered output report of a run.
type OutputsReport struct {
	Run      RunID         `json:"run"`
	SinceSeq int64         `json:"sinceSeq,omitempty"`
	Entries  []OutputEntry `json:"entries"`
}

type pendingSubmission struct {
	seq  int64
	data SubmittedData
}

// Outputs returns accepted outputs, accepted-submission artifacts, and
// non-empty settled child yields for run strictly after sinceSeq (all entries
// when sinceSeq is 0), ordered by journal sequence number.
func (e *Engine) Outputs(run RunID, sinceSeq int64) (OutputsReport, error) {
	if sinceSeq < 0 {
		return OutputsReport{}, fmt.Errorf("%w: --since-seq must be 0 or more", ErrRejected)
	}
	recs, err := e.readRecords(run)
	if err != nil {
		return OutputsReport{}, err
	}
	instDef := map[string]string{}
	visits := map[string]map[string]int{}
	openToken := map[string]string{}
	pending := map[string]pendingSubmission{}

	visitOf := func(inst, state string) int {
		if state == "" {
			return 0
		}
		m := visits[inst]
		if m == nil {
			m = map[string]int{}
			visits[inst] = m
		}
		if m[state] == 0 {
			m[state] = 1
		}
		return m[state]
	}

	entries := []OutputEntry{}
	for _, r := range recs {
		switch r.Kind {
		case JournalRunStarted:
			var d RunStartedData
			if json.Unmarshal(r.Data, &d) == nil {
				instDef[""] = d.Def
			}
		case JournalChildSpawned:
			var d ChildSpawnedData
			if json.Unmarshal(r.Data, &d) == nil {
				instDef[d.ID] = d.Def
			}
		case JournalTransition:
			delete(pending, r.Instance)
			delete(openToken, r.Instance)
			var d TransitionData
			if json.Unmarshal(r.Data, &d) == nil && d.To != "" {
				if visits[r.Instance] == nil {
					visits[r.Instance] = map[string]int{}
				}
				visits[r.Instance][d.To]++
			}
		case JournalInstructionIssued:
			var d InstructionIssuedData
			if json.Unmarshal(r.Data, &d) == nil {
				openToken[r.Instance] = d.Token
				delete(pending, r.Instance)
			}
		case JournalSubmitted:
			var d SubmittedData
			if json.Unmarshal(r.Data, &d) == nil && d.Token != "" && d.Token == openToken[r.Instance] {
				pending[r.Instance] = pendingSubmission{seq: r.Seq, data: d}
			}
		case JournalSubmissionRefused, JournalRefused, JournalRouteOffCandidates, JournalPromptOffCandidates, JournalBackoffScheduled:
			delete(pending, r.Instance)
		case JournalAccepted:
			var d AcceptedData
			if json.Unmarshal(r.Data, &d) != nil {
				continue
			}
			defName := instDef[r.Instance]
			v := visitOf(r.Instance, r.State)
			if sub, ok := pending[r.Instance]; ok {
				if sub.seq > sinceSeq && len(sub.data.Artifacts) > 0 {
					for _, name := range slices.Sorted(maps.Keys(sub.data.Artifacts)) {
						ref := sub.data.Artifacts[name]
						entries = append(entries, OutputEntry{
							Seq:      sub.seq,
							Key:      "artifact:" + name,
							Kind:     "artifact",
							Def:      defName,
							State:    r.State,
							Instance: r.Instance,
							Visit:    v,
							Hash:     ref.Hash,
							Path:     ref.Path,
						})
					}
				}
				delete(pending, r.Instance)
			}
			delete(openToken, r.Instance)
			if r.Seq > sinceSeq {
				entries = append(entries, OutputEntry{
					Seq:      r.Seq,
					Key:      "state:" + defName + "/" + r.State,
					Kind:     "accepted",
					Def:      defName,
					State:    r.State,
					Instance: r.Instance,
					Visit:    v,
					Hash:     sha256JSON(d.Output),
					Value:    d.Output,
					Computed: d.Computed,
				})
			}
		case JournalChildSettled:
			if r.Seq <= sinceSeq {
				continue
			}
			var d ChildSettledData
			if json.Unmarshal(r.Data, &d) != nil || len(bytes.TrimSpace(d.Result)) == 0 {
				continue
			}
			parentDef := instDef[r.Instance]
			entries = append(entries, OutputEntry{
				Seq:      r.Seq,
				Key:      "yield:" + parentDef + "/" + d.State,
				Kind:     "yield",
				Def:      parentDef,
				State:    d.State,
				Instance: d.ID,
				Visit:    visitOf(r.Instance, d.State),
				Hash:     sha256JSON(d.Result),
				Value:    d.Result,
				Outcome:  d.Outcome,
			})
		}
	}

	slices.SortStableFunc(entries, func(a, b OutputEntry) int {
		return cmp.Compare(a.Seq, b.Seq)
	})
	return OutputsReport{
		Run:      run,
		SinceSeq: sinceSeq,
		Entries:  entries,
	}, nil
}

func sha256JSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err == nil {
		trimmed = buf.Bytes()
	}
	sum := sha256.Sum256(trimmed)
	return hex.EncodeToString(sum[:])
}

// RenderOutputs formats an OutputsReport as a compact aligned table.
func RenderOutputs(rep OutputsReport) string {
	rows := make([][]string, 0, len(rep.Entries)+1)
	rows = append(rows, []string{"SEQ", "KIND", "KEY", "INSTANCE", "HASH", "PATH/SIZE"})
	for _, e := range rep.Entries {
		hash := e.Hash
		if len(hash) > 12 {
			hash = hash[:12]
		}
		loc := e.Path
		if loc == "" && len(e.Value) > 0 {
			loc = strconv.Itoa(len(e.Value)) + "B"
		}
		rows = append(rows, []string{
			strconv.FormatInt(e.Seq, 10),
			e.Kind,
			e.Key,
			e.Instance,
			hash,
			loc,
		})
	}
	return renderTable(rows)
}

func renderTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	widths := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, cell := range r {
			if len(cell) > widths[i] {
				widths[i] = len(cell)
			}
		}
	}
	var b strings.Builder
	for _, r := range rows {
		for i, cell := range r {
			if i > 0 {
				b.WriteString("  ")
			}
			b.WriteString(cell)
			if i < len(r)-1 {
				for range widths[i] - len(cell) {
					b.WriteByte(' ')
				}
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}
