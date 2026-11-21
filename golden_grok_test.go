package main

import "strconv"

func grokTurn(age float64, usage map[string]any) map[string]any {
	return map[string]any{"timestamp": iso(age), "params": map[string]any{
		"update": map[string]any{"sessionUpdate": "turn_completed", "usage": usage},
	}}
}

func grokSession(w *world, home, enc, sid string, summary, signals map[string]any, updates ...any) {
	dir := home + "/sessions/" + enc + "/" + sid + "/"
	w.json(dir+"summary.json", summary, 0)
	w.json(dir+"signals.json", signals, 0)
	w.lines(dir+"updates.jsonl", 0, updates...)
}

func grokBilling(w *world, home string, data map[string]any) {
	w.json(home+"/hud/billing-cache.json", map[string]any{
		"version": 5, "fetchedAt": iso(5), "data": data,
	}, 0)
}

var grokWeekly = map[string]any{
	"percent": 37.0, "metric": "weekly_percent", "periodType": "weekly",
	"periodStart": iso(86400 * 2), "periodEnd": iso(-86400*4 - 3600),
	"weekStart": iso(86400 * 2), "weekEnd": iso(-86400*4 - 3600),
	"monthStart": iso(86400 * 3), "monthEnd": iso(-86400 * 27),
	"used": 1500.0, "limit": 5000.0,
}

func grokWorldAt(w *world, home string) {
	pid := w.sleeper("grokfake")
	enc := "%2Fwork%2Fgrok%20proj"
	w.json(home+"/active_sessions.json", []any{
		map[string]any{"session_id": "sess-live", "cwd": "/work/grok proj", "pid": pid, "opened_at": iso(1800)},
		map[string]any{"session_id": "sess-dead", "cwd": "/work/other", "pid": 99999999, "opened_at": iso(90000)},
	}, 0)
	grokSession(w, home, enc, "sess-live",
		map[string]any{"current_model_id": "grok-5", "reasoning_effort": "high",
			"generated_title": "A very long generated title that needs clipping", "last_active_at": iso(5)},
		map[string]any{"primaryModelId": "grok-5-fast", "contextTokensUsed": 150000, "contextWindowTokens": 500000,
			"sessionDurationSeconds": 3725, "turnCount": 12, "toolCallCount": 40},
		grokTurn(3000, map[string]any{"inputTokens": 1000, "outputTokens": 200, "totalTokens": 1200, "costUsdTicks": 1500000000, "modelCalls": 2}),
		grokTurn(100000, map[string]any{"inputTokens": 5000, "outputTokens": 800, "totalTokens": 5800, "costUsdTicks": 90000000000}),
		map[string]any{"params": map[string]any{"_meta": map[string]any{"totalTokens": 175000}, "update": map[string]any{"sessionUpdate": "agent_message"}}},
	)
	grokSession(w, home, "%2Fwork%2Fother", "sess-dead",
		map[string]any{"session_summary": "Dead session", "git_root_dir": "/work/other"},
		map[string]any{"contextTokensUsed": 460000, "contextWindowTokens": 500000},
		grokTurn(90000, map[string]any{"inputTokens": 10, "outputTokens": 2}),
		map[string]any{"params": map[string]any{"update": map[string]any{"sessionUpdate": "auto_compact_completed", "tokens_after": 440000}}},
	)
	w.lines(home+"/logs/unified.jsonl", 0,
		`not json but "pid":`+strconv.Itoa(pid),
		map[string]any{"pid": pid, "sid": "sess-live", "msg": "x"},
		map[string]any{"pid": 1, "sid": "other"},
	)
}

func grokWorld(w *world) {
	grokWorldAt(w, ".grok")
	grokBilling(w, ".grok", grokWeekly)
}

func grokUsage(data map[string]any) func(w *world) {
	return func(w *world) {
		grokWorldAt(w, ".grok")
		grokBilling(w, ".grok", data)
	}
}

func init() {
	home := map[string]string{"GROK_HOME": "{{HOME}}/.grok"}
	register(
		golden{name: "grok-once", args: []string{"-grok", "--no-color"}, stdin: "<null>", setup: grokWorld},
		golden{name: "grok-once-color", args: []string{"-grok"}, stdin: "<null>", setup: grokWorld},
		golden{name: "grok-effort", args: []string{"-grok", "--no-color", "--effort", "low"}, stdin: "<null>", setup: grokWorld},
		golden{name: "grok-no-usage", args: []string{"-grok", "--no-color", "--no-usage"}, stdin: "<null>", setup: grokWorld},
		golden{name: "grok-columns", args: []string{"-grok", "--no-color"}, stdin: "<null>", setup: grokWorld, env: map[string]string{"COLUMNS": "40"}},
		golden{name: "grok-session", args: []string{"-grok", "--no-color", "--session", "sess-dead"}, stdin: "<null>", setup: grokWorld},
		golden{name: "grok-session-unknown", args: []string{"-grok", "--no-color", "--session", "nope"}, stdin: "<null>", setup: grokWorld},
		golden{name: "grok-cwd", args: []string{"-grok", "--no-color", "--cwd", "/work/other"}, stdin: "<null>", setup: grokWorld},
		golden{name: "grok-cwd-miss", args: []string{"-grok", "--no-color", "--cwd", "/nowhere"}, stdin: "<null>", setup: grokWorld},
		golden{name: "grok-empty", args: []string{"-grok"}, stdin: "<null>"},
		golden{name: "grok-version", args: []string{"-grok", "--version"}, stdin: "<null>"},
		golden{name: "grok-json", args: []string{"-grok", "--json", "--no-usage"}, stdin: "<null>",
			setup: func(w *world) { grokWorld(w) }, json: true, env: map[string]string{"GROK_HOME": "{{HOME}}/.grok"}},
		golden{name: "grok-bg-env", args: []string{"-grok"}, stdin: "<null>", setup: grokWorld, env: map[string]string{"GROK_HUD_BG": "#112233"}},
		golden{name: "grok-bg-none", args: []string{"-grok"}, stdin: "<null>", setup: grokWorld, env: map[string]string{"GROK_HUD_BG": "none"}},
		golden{name: "grok-no-color-env", args: []string{"-grok"}, stdin: "<null>", setup: grokWorld, env: map[string]string{"NO_COLOR": "1"}},
		golden{name: "grok-theme-tokyo", args: []string{"-grok"}, stdin: "<null>", setup: func(w *world) {
			grokWorld(w)
			w.write(".grok/config.toml", "# theme = \"x\"\ntheme = \"tokyo-night\" # c\n", 0)
		}},
		golden{name: "grok-theme-auto-light", args: []string{"-grok"}, stdin: "<null>", setup: func(w *world) {
			grokWorld(w)
			w.write(".config/kdeglobals", "ColorScheme=BreezeLight\n", 0)
		}},
		golden{name: "grok-theme-colorfgbg", args: []string{"-grok"}, stdin: "<null>", setup: grokWorld, env: map[string]string{"COLORFGBG": "0;15"}},
		golden{name: "grok-limit-reached", args: []string{"-grok", "--no-color"}, stdin: "<null>", setup: grokUsage(map[string]any{"percent": 100.0, "periodEnd": iso(-3660), "periodType": "weekly"})},
		golden{name: "grok-monthly-abs", args: []string{"-grok", "--no-color"}, stdin: "<null>", setup: grokUsage(map[string]any{"percent": 75.0, "metric": "monthly_absolute", "periodType": "monthly", "used": 1500.0, "limit": 2000.0, "periodEnd": iso(-86400 * 2)})},
		golden{name: "grok-high", args: []string{"-grok"}, stdin: "<null>", setup: grokUsage(map[string]any{"percent": 95.0, "periodEnd": iso(-1800)})},
		golden{name: "grok-reset-soon", args: []string{"-grok", "--no-color"}, stdin: "<null>", setup: grokUsage(map[string]any{"percent": 72.0, "periodEnd": iso(10)})},
		golden{name: "grok-no-allowance-go", args: []string{"-grok", "--no-color"}, stdin: "<null>", setup: grokUsage(map[string]any{"metric": "no_allowance", "periodEnd": iso(-3600), "weekStart": iso(86400 * 2), "weekEnd": iso(-3600)})},
		golden{name: "grok-stale-cache", args: []string{"-grok", "--no-color"}, stdin: "<null>", setup: func(w *world) {
			grokWorldAt(w, ".grok")
			w.json(".grok/hud/billing-cache.json", map[string]any{"version": 5, "fetchedAt": iso(120), "data": grokWeekly}, 0)
		}},
		golden{name: "grok-mux", args: []string{"-grok", "--no-color", "--cwd", "/nowhere"}, stdin: "<null>", setup: grokWorld, env: map[string]string{"HERDR_ENV": "1"}},
		golden{name: "grok-tui-first", args: []string{"-grok", "-tui"}, env: home, setup: grokWorld, runs: 2,
			stdin: `{"session_id":"sess-live","workspace":{"current_dir":"/work/grok proj"},"trigger":"state","effort":{"level":"max"}}`},
		golden{name: "grok-tui-refresh", args: []string{"-grok", "-tui"}, env: home, setup: func(w *world) {
			grokWorld(w)
			w.write(".grok/hud/tui-usage.line", "Usage old cached line\n", 0)
		}, stdin: `{"session_id":"sess-live","cwd":"/work/grok proj","trigger":"refresh_interval"}`},
		golden{name: "grok-tui-state-cached", args: []string{"-grok", "-tui"}, env: home, setup: func(w *world) {
			grokWorld(w)
			w.write(".grok/hud/tui-usage.line", "Usage old cached line\n", 0)
		}, stdin: `{"session_id":"sess-live","trigger":"state"}`},
		golden{name: "grok-tui-no-session", args: []string{"-grok", "-tui"}, env: home, setup: func(w *world) {
			grokWorld(w)
			w.write(".grok/hud/tui-usage.line", "Usage old cached line\n", 0)
		}, stdin: `{"session_id":"nope","trigger":"state"}`},
		golden{name: "grok-tui-invalid", args: []string{"-grok", "-tui"}, env: home, setup: grokWorld, stdin: "{nope"},
		golden{name: "grok-pty-once", args: []string{"-grok"}, stdin: "<null>", setup: grokWorld, pty: "120 5"},
		golden{name: "grok-pty-watch", args: []string{"-grok", "--watch", "--interval", "200"}, stdin: "<null>", setup: grokWorld, pty: "120 5", watch: true},
		golden{name: "grok-pty-watch-top", args: []string{"-grok", "-w", "-n", "200", "--no-color"}, stdin: "<null>", setup: grokWorld, pty: "60 6", watch: true,
			env: map[string]string{"GROK_HUD_FLUSH_BOTTOM": "0", "GROK_HUD_PANE_ROWS": "5"}},
		golden{name: "gemini-pty-watch", args: []string{"-gemini", "--watch", "--interval", "200"}, stdin: "<null>", setup: agyWorld, pty: "100 5", watch: true},
		golden{name: "gemini-pty-watch-rows", args: []string{"-gemini", "-w", "--interval", "200", "--no-color"}, stdin: "<null>", setup: agyWorld, pty: "60 6", watch: true, env: map[string]string{"AGY_HUD_PANE_ROWS": "5"}},
		golden{name: "gemini-pty-once", args: []string{"-gemini"}, stdin: "<null>", setup: agyWorld, pty: "40 5"},
		golden{name: "claude-pty", args: []string{"-claude"}, stdin: "<null>", pty: "80 5"},
	)
}
