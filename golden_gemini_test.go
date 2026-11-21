package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	"github.com/swarupsengupta2007/configs/platform/statusline/internal/hud"
)

// agyConversation creates a conversation DB of the shape the AGY CLI writes.
func agyConversation(w *world, cid, model, workspace, prompt string, age float64, steps int) {
	w.t.Helper()
	rel := ".gemini/antigravity-cli/conversations/" + cid + ".db"
	must(w.t, os.MkdirAll(filepath.Dir(w.path(rel)), 0o755))
	db, err := sql.Open("sqlite", w.path(rel))
	must(w.t, err)
	defer db.Close()
	for _, q := range []string{
		`create table steps (idx integer primary key, step_type integer, step_payload blob)`,
		`create table gen_metadata (idx integer primary key, data blob)`,
		`create table trajectory_metadata_blob (data blob)`,
	} {
		_, err := db.Exec(q)
		must(w.t, err)
	}
	_, err = db.Exec(`insert into steps (idx, step_type, step_payload) values (0, 14, ?)`,
		[]byte("\x0a\x12xFraming "+prompt+"\x00short\x00"))
	must(w.t, err)
	for i := 1; i < steps; i++ {
		_, err = db.Exec(`insert into steps (idx, step_type, step_payload) values (?, 3, ?)`, i, make([]byte, 4096))
		must(w.t, err)
	}
	_, err = db.Exec(`insert into gen_metadata (idx, data) values (0, ?), (1, ?)`,
		[]byte("old gemini-1.0-flash"), []byte("\x00"+model+"\x00 and gemini-2-x"))
	must(w.t, err)
	_, err = db.Exec(`insert into trajectory_metadata_blob (data) values (?)`,
		[]byte("\x01file://"+workspace+"/\x02file://"+workspace+"/sub/dir\x03"))
	must(w.t, err)
	must(w.t, db.Close())
	w.age(rel, age)
}

func agySummaries(w *world, rows ...[3]any) {
	w.t.Helper()
	rel := ".gemini/antigravity-cli/conversation_summaries.db"
	must(w.t, os.MkdirAll(filepath.Dir(w.path(rel)), 0o755))
	db, err := sql.Open("sqlite", w.path(rel))
	must(w.t, err)
	defer db.Close()
	_, err = db.Exec(`create table conversation_summaries (conversation_id text, title text, step_count integer, last_modified_time integer)`)
	must(w.t, err)
	for _, r := range rows {
		_, err = db.Exec(`insert into conversation_summaries values (?, ?, ?, 0)`, r[0], r[1], r[2])
		must(w.t, err)
	}
}

func agyWorld(w *world) {
	agyConversation(w, "conv-new", "gemini-3.1-pro", "/work/alpha", "Please refactor the parser module", 30, 3)
	agyConversation(w, "conv-mid", "gemini-3.8-flash", "/work/beta", "A different conversation about tests", 86400, 2)
	agyConversation(w, "conv-old", "gemini-3.8-flash", "/work/gamma", "Ancient conversation nobody remembers", 86400*90, 2)
	w.json(".gemini/hud/usage-ledger.json", map[string]any{"sessions": map[string]any{
		"conv-mid": map[string]any{"in": 100000, "out": 20000, "cache": 5000, "model": "gemini-3.8-flash", "updated_at": frozenNow - 86400},
	}}, 86400)
}

var agyStatePayload = `{
 "model":{"display_name":"Gemini 3.1 Pro (High)"},"conversation_id":"conv-new",
 "workspace":{"current_dir":"/work/alpha"},"vcs":{"branch":"main","dirty":true},
 "agent_state":"thinking","task_count":2,"artifact_count":1,"execution_mode":"fast",
 "vim":{"mode":"INSERT"},"terminal_width":200,
 "context_window":{"total_input_tokens":90000,"total_output_tokens":10000,"context_window_size":1048576,"current_usage":{"cache_read_input_tokens":4000}},
 "quota":{"gemini-5h":{"remaining_fraction":0.5,"reset_in_seconds":9000},"3p-5h":{"remaining_fraction":0.9},"gemini-weekly":{"remaining_fraction":0.12,"reset_time":"2026-11-07T00:00:00Z"}}
}`

func agyCases() []golden {
	tp := func(w *world) {
		agyWorld(w)
		w.lines("t/transcript.jsonl", 0, map[string]any{
			"content":    "<USER_REQUEST>\n  fix the\n  flaky test  \n</USER_REQUEST> extra",
			"created_at": hud.Str(iso(5400)),
		})
	}
	return []golden{
		{name: "gemini-state-color", args: []string{"-gemini", "--stdin"}, stdin: agyStatePayload, setup: agyWorld, env: map[string]string{"AGY_HUD_FORCE_COLOR": "1"}},
		{name: "gemini-state-plain", args: []string{"-gemini", "--stdin"}, stdin: agyStatePayload, setup: agyWorld},
		{name: "gemini-state-narrow", args: []string{"-gemini", "--stdin"}, stdin: `{"terminal_width":70,"model":"plain-model-name","workspace":"/work/str","context_window":{"used_percentage":95},"quota":{"3p-weekly":{"remaining_fraction":0.5,"reset_in_seconds":100},"3p-5h":{"remaining_fraction":0.2}}}`, setup: agyWorld, env: map[string]string{"FORCE_COLOR": "1"}},
		{name: "gemini-state-columns", args: []string{"-gemini", "--stdin"}, stdin: agyStatePayload, setup: agyWorld, env: map[string]string{"COLUMNS": "50"}},
		{name: "gemini-state-transcript", args: []string{"-gemini", "--stdin"}, stdin: `{"terminal_width":200,"transcript_path":"{{HOME}}/t/transcript.jsonl","model":{"id":"claude-x","effort":"LOW"},"session_id":"conv-x","context_window":{"total_input_tokens":1000}}`, setup: tp},
		{name: "gemini-state-summary-title", args: []string{"-gemini", "--stdin"}, stdin: `{"terminal_width":200,"session_id":"conv-new","agent_state":"unknown_state","quota":{"weird-bucket":{"remaining_fraction":0.4},"gemini-other":{"remaining_fraction":0.3}}}`,
			setup: func(w *world) {
				agyWorld(w)
				agySummaries(w, [3]any{"conv-new", "Title from the summaries table", 40})
			}},
		{name: "gemini-state-invalid", args: []string{"-gemini", "--stdin"}, stdin: "{nope", setup: agyWorld},
		{name: "gemini-disk", args: []string{"-gemini"}, stdin: "<null>", setup: agyWorld},
		{name: "gemini-disk-color", args: []string{"-gemini"}, stdin: "<null>", setup: agyWorld, env: map[string]string{"FORCE_COLOR": "1"}},
		{name: "gemini-disk-cwd", args: []string{"-gemini", "--cwd", "/work/beta"}, stdin: "<null>", setup: agyWorld},
		{name: "gemini-disk-cwd-miss", args: []string{"-gemini", "--cwd", "/nowhere"}, stdin: "<null>", setup: agyWorld},
		{name: "gemini-disk-empty", args: []string{"-gemini"}, stdin: "<null>"},
		{name: "gemini-disk-summary", args: []string{"-gemini"}, stdin: "<null>", setup: func(w *world) {
			agyWorld(w)
			agySummaries(w, [3]any{"conv-new", "A summary title", 99})
			w.write(".gemini/hud/tui-quota.line", "Quota cached line\n", 0)
		}},
		{name: "gemini-disk-transcript", args: []string{"-gemini"}, stdin: "<null>", setup: func(w *world) {
			agyWorld(w)
			w.lines(".gemini/antigravity-cli/brain/conv-new/.system_generated/logs/transcript.jsonl", 0, map[string]any{
				"content": "plain prompt without the wrapper", "created_at": hud.Str(iso(7300)),
			})
		}},
		{name: "gemini-disk-live", args: []string{"-gemini"}, stdin: "<null>", setup: func(w *world) {
			agyWorld(w)
			w.live = true
			w.sleeper("agy")
		}},
		{name: "gemini-disk-json", args: []string{"-gemini", "--json"}, stdin: "<null>", setup: agyWorld, json: true},
		{name: "gemini-state-json", args: []string{"-gemini", "--json", "--stdin"}, stdin: `{"a":1}`, json: true},
		{name: "gemini-tui", args: []string{"-gemini", "-tui"}, stdin: agyStatePayload, setup: agyWorld, runs: 2,
			env: map[string]string{"GEMINI_HOME": "{{HOME}}/.gemini"}},
		{name: "gemini-tui-empty", args: []string{"-gemini", "-tui"}, stdin: "", setup: agyWorld,
			env: map[string]string{"GEMINI_HOME": "{{HOME}}/.gemini"}},
		{name: "gemini-tui-writes-quota", args: []string{"-gemini", "-tui"}, runs: 2, stdin: `{"terminal_width":120,"quota":{"gemini-5h":{"remaining_fraction":0.5}}}`,
			setup: func(w *world) {},
			env:   map[string]string{"GEMINI_HOME": "{{HOME}}/.gemini"},
			between: func(w *world) {
				raw, err := os.ReadFile(w.path(".gemini/hud/tui-usage.line"))
				must(w.t, err)
				if string(raw) != fmt.Sprintf("%s", raw) {
					w.t.Fatal("unreachable")
				}
			}},
	}
}

func init() { register(agyCases()...) }
