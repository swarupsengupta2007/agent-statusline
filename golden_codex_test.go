package main

import (
	"database/sql"
	"os"
	"path/filepath"
)

const (
	codexSID  = "019f3731-a05f-7473-828e-aeceb09e9fd3"
	codexSID2 = "019f3731-b000-7473-828e-aeceb09e9fd4"
)

func codexEvent(age float64, payload map[string]any) map[string]any {
	return map[string]any{"type": "event_msg", "timestamp": iso(age), "payload": payload}
}

func codexTokens(age float64, last, total map[string]any, rate map[string]any) map[string]any {
	return codexEvent(age, map[string]any{"type": "token_count", "rate_limits": rate, "info": map[string]any{
		"last_token_usage": last, "total_token_usage": total, "model_context_window": 258400,
	}})
}

func codexRollout(w *world, rel, sid, cwd string, age float64, recs ...any) string {
	head := []any{
		map[string]any{"type": "session_meta", "timestamp": iso(7300), "payload": map[string]any{"id": sid, "cwd": cwd}},
		map[string]any{"type": "turn_context", "timestamp": iso(7000), "payload": map[string]any{"model": "gpt-5.6-terra", "cwd": cwd,
			"collaboration_mode": map[string]any{"settings": map[string]any{"reasoning_effort": "high"}}}},
		codexEvent(7000, map[string]any{"type": "task_started"}),
	}
	return w.lines(rel, age, append(head, recs...)...)
}

var codexRate = map[string]any{
	"plan_type": "plus",
	"primary":   map[string]any{"used_percent": 42.5, "window_minutes": 300, "resets_at": frozenNow + 3600},
	"secondary": map[string]any{"used_percent": 91.0, "window_minutes": 10080, "resets_at": frozenNow + 86400*3 + 7200},
}

func codexThreads(w *world, rows ...[9]any) {
	w.t.Helper()
	must(w.t, os.MkdirAll(w.path(".codex"), 0o755))
	db, err := sql.Open("sqlite", filepath.Join(w.path(".codex"), "state_5.sqlite"))
	must(w.t, err)
	defer db.Close()
	_, err = db.Exec(`create table threads (id text, rollout_path text, cwd text, title text, model text, reasoning_effort text, tokens_used integer, created_at integer, updated_at integer, archived integer)`)
	must(w.t, err)
	for _, r := range rows {
		_, err = db.Exec(`insert into threads values (?,?,?,?,?,?,?,?,?,0)`, r[0], r[1], r[2], r[3], r[4], r[5], r[6], r[7], r[8])
		must(w.t, err)
	}
}

func codexWorld(w *world) {
	w.write(".codex/config.toml", "model = \"gpt-5.6-sol\"\nmodel_reasoning_effort = \"medium\"\n", 0)
	w.json(".codex/models_cache.json", map[string]any{"models": []any{
		map[string]any{"slug": "gpt-5.6-sol", "context_window": 400000, "effective_context_window_percent": 95},
		map[string]any{"slug": "gpt-5.6-terra", "max_context_window": 272000},
	}}, 0)
	cwd := w.path("src/proj")
	must(w.t, os.MkdirAll(cwd, 0o755))
	p := codexRollout(w, ".codex/sessions/2026/11/04/rollout-2026-11-04T10-00-00-"+codexSID+".jsonl", codexSID, cwd, 60,
		codexTokens(600,
			map[string]any{"input_tokens": 120000, "cached_input_tokens": 80000, "output_tokens": 4000, "total_tokens": 124000},
			map[string]any{"total_tokens": 512000}, codexRate),
		codexEvent(500, map[string]any{"type": "task_started"}),
		codexTokens(60,
			map[string]any{"input_tokens": 200000, "cached_input_tokens": 150000, "output_tokens": 20000, "total_tokens": 220000},
			map[string]any{"total_tokens": 732000}, codexRate),
	)
	old := codexRollout(w, ".codex/sessions/2026/09/01/rollout-2026-09-01T10-00-00-"+codexSID2+".jsonl", codexSID2, w.path("src/other"), 86400*60,
		map[string]any{"type": "event_msg", "timestamp": iso(86400 * 60), "payload": map[string]any{"type": "token_count",
			"info": map[string]any{"last_token_usage": map[string]any{"input_tokens": 9000, "total_tokens": 9000}}}},
	)
	codexThreads(w,
		[9]any{codexSID, p, cwd, "Refactor the\nparser so that it stops allocating", "gpt-5.6-terra", "high", 700000, frozenNow - 7300, frozenNow - 60},
		[9]any{codexSID2, old, w.path("src/other"), "Old thread", "", "", 0, frozenNow - 86400*60, frozenNow - 86400*60},
	)
}

func init() {
	cwdArg := []string{"--cwd", "{{HOME}}/src/proj"}
	full := append([]string{"-codex", "--layout", "full"}, cwdArg...)
	register(
		golden{name: "codex-additive", args: append([]string{"-codex", "--no-color"}, cwdArg...), stdin: "<null>", setup: codexWorld},
		golden{name: "codex-additive-color", args: append([]string{"-codex"}, cwdArg...), stdin: "<null>", setup: codexWorld},
		golden{name: "codex-full", args: full, stdin: "<null>", setup: codexWorld},
		golden{name: "codex-full-plain", args: append(full, "--no-color"), stdin: "<null>", setup: codexWorld},
		golden{name: "codex-full-thresholds", args: append(full, "--no-color", "--warn", "10", "--crit", "20"), stdin: "<null>", setup: codexWorld},
		golden{name: "codex-layout-env", args: append([]string{"-codex", "--no-color"}, cwdArg...), stdin: "<null>", setup: codexWorld, env: map[string]string{"CODEX_HUD_LAYOUT": "verbose"}},
		golden{name: "codex-bg-none", args: full, stdin: "<null>", setup: codexWorld, env: map[string]string{"CODEX_HUD_BG": "none"}},
		golden{name: "codex-bg-custom", args: full, stdin: "<null>", setup: codexWorld, env: map[string]string{"CODEX_HUD_BG": "#102030"}},
		golden{name: "codex-no-color-env", args: full, stdin: "<null>", setup: codexWorld, env: map[string]string{"NO_COLOR": "1"}},
		golden{name: "codex-no-color-forced", args: full, stdin: "<null>", setup: codexWorld, env: map[string]string{"NO_COLOR": "1", "CODEX_HUD_FORCE_COLOR": "1"}},
		golden{name: "codex-session", args: []string{"-codex", "--no-color", "--layout", "full", "--session", codexSID2}, stdin: "<null>", setup: codexWorld},
		golden{name: "codex-session-env", args: []string{"-codex", "--no-color", "--layout", "full"}, stdin: "<null>", setup: codexWorld, env: map[string]string{"CODEX_SESSION_ID": codexSID}},
		golden{name: "codex-session-unknown", args: []string{"-codex", "--no-color", "--session", "nope"}, stdin: "<null>", setup: codexWorld},
		golden{name: "codex-json", args: append([]string{"-codex", "--json"}, cwdArg...), stdin: "<null>", setup: codexWorld, json: true},
		golden{name: "codex-json-none", args: []string{"-codex", "--json", "--session", "nope"}, stdin: "<null>", setup: codexWorld, json: true},
		golden{name: "codex-no-cwd-newest", args: []string{"-codex", "--no-color", "--layout", "full"}, stdin: "<null>", setup: codexWorld},
		golden{name: "codex-empty-home", args: []string{"-codex", "--layout", "full"}, stdin: "<null>"},
		golden{name: "codex-version", args: []string{"-codex", "--version"}, stdin: "<null>"},
		golden{name: "codex-cwd-miss", args: []string{"-codex", "--no-color", "--cwd", "/nowhere"}, stdin: "<null>", setup: codexWorld},
		golden{name: "codex-mux-stale", args: []string{"-codex", "--no-color", "--cwd", "{{HOME}}/src/other"}, stdin: "<null>", setup: codexWorld, env: map[string]string{"HERDR_ENV": "1"}},
		golden{name: "codex-stale-review", args: []string{"-codex", "--no-color", "--layout", "full", "--cwd", "{{HOME}}/src/other"}, stdin: "<null>", setup: codexWorld},
		golden{name: "codex-mux-recent", args: append([]string{"-codex", "--no-color"}, cwdArg...), stdin: "<null>", setup: codexWorld, env: map[string]string{"TMUX": "x"}},
		golden{
			name: "codex-no-sqlite", args: []string{"-codex", "--no-color", "--layout", "full"}, stdin: "<null>",
			setup: func(w *world) {
				codexWorld(w)
				must(w.t, os.Remove(w.path(".codex/state_5.sqlite")))
			},
		},
		golden{
			name: "codex-rate-stale", args: []string{"-codex", "--no-color", "--layout", "full"}, stdin: "<null>",
			setup: func(w *world) {
				w.write(".codex/config.toml", "model = \"gpt-5.5\"\n", 0)
				codexRollout(w, ".codex/sessions/rollout-a-b-c-d-e-f.jsonl", "sid-old", "/x", 86400*2,
					map[string]any{"type": "event_msg", "timestamp": iso(86400 * 2), "payload": map[string]any{"type": "token_count", "rate_limits": codexRate,
						"info": map[string]any{"last_token_usage": map[string]any{"input_tokens": 50, "total_tokens": 50}}}})
			},
		},
		golden{
			name: "codex-live-empty", args: []string{"-codex", "--no-color", "--layout", "full", "--cwd", "{{HOME}}/src/other"}, stdin: "<null>",
			setup: func(w *world) {
				codexWorld(w)
				w.live = true
				w.sleeper("codex")
				w.write(".codex/shell_snapshots/019f3731-ffff-7473-828e-aeceb09e9fd9.123.sh", "x", 900)
			},
		},
		golden{
			name: "codex-live-recent", args: append([]string{"-codex", "--no-color", "--layout", "full"}, cwdArg...), stdin: "<null>",
			setup: func(w *world) {
				codexWorld(w)
				w.live = true
				w.sleeper("codex")
			},
		},
		golden{name: "codex-pty-once", args: []string{"-codex", "--layout", "full", "--cwd", "{{HOME}}/src/proj"}, stdin: "<null>", setup: codexWorld, pty: "90 5"},
		golden{name: "codex-pty-once-thin", args: []string{"-codex", "--cwd", "{{HOME}}/src/proj"}, stdin: "<null>", setup: codexWorld, pty: "60 4"},
		golden{name: "codex-pty-fill-env", args: []string{"-codex", "--cwd", "{{HOME}}/src/proj"}, stdin: "<null>", setup: codexWorld, pty: "60 4", env: map[string]string{"CODEX_HUD_FILL": "1"}},
		golden{name: "codex-pty-watch-thin", args: []string{"-codex", "--watch", "--interval", "200", "--cwd", "{{HOME}}/src/proj"}, stdin: "<null>", setup: codexWorld, pty: "100 5", watch: true},
		golden{name: "codex-pty-watch-full", args: []string{"-codex", "--watch", "--interval", "200", "--layout", "full", "--cwd", "{{HOME}}/src/proj"}, stdin: "<null>", setup: codexWorld, pty: "100 5", watch: true,
			env: map[string]string{"CODEX_HUD_PANE_ROWS": "4", "FORCE_COLOR": "1"}},
	)
}
