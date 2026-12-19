package wf_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

const (
	sdSeedGuard = `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n"
	sdSeedInit  = `{"type":"system","subtype":"init","permissionMode":"dontAsk"}` + "\n"
	sdSeedOK    = `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1}` + "\n"
	sdSeedTurn  = sdSeedInit + `{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n" + sdSeedOK
	sdSeedReady = sdSeedGuard + sdSeedTurn + sdSeedTurn

	sdCodexSeedReady = `{"type":"thread.started","thread_id":"019d-codex-seed"}` + "\n" +
		`{"type":"turn.started"}` + "\n" +
		`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"READY"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":5}}` + "\n"
)

// sdSeeds is the run's seed records, in order.
func sdSeeds(t *testing.T, r *drRig) []wf.HeadlessSeedData {
	t.Helper()
	unlock, err := r.j.Journal.Lock(r.d.Run)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	recs, err := r.j.Records(r.d.Run)
	if err != nil {
		t.Fatal(err)
	}
	var out []wf.HeadlessSeedData
	for _, rec := range recs {
		if rec.Kind != wf.JournalHeadlessSeeded {
			continue
		}
		var d wf.HeadlessSeedData
		if err := json.Unmarshal(rec.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func argAfter(argv []string, flag string) string {
	if i := slices.Index(argv, flag); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}
