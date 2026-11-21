package main

func claudeTurn(id, req, model string, age float64, usage map[string]any) map[string]any {
	return map[string]any{
		"type": "assistant", "timestamp": iso(age), "requestId": req,
		"message": map[string]any{"id": id, "model": model, "usage": usage},
	}
}

// claudeHome writes a transcript that exercises pricing, dedupe and titles.
func claudeHome(w *world, rel string) string {
	return w.lines(rel+"/projects/slug/sess.jsonl", 60,
		map[string]any{"type": "user", "isMeta": true, "message": map[string]any{"content": "meta, skipped"}},
		map[string]any{"type": "user", "message": map[string]any{"content": "<command-name>/clear</command-name>"}},
		map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "  fix   the build\nplease and make it fast please and then some more words here  "}}}},
		map[string]any{"type": "ai-title", "aiTitle": "An AI title"},
		map[string]any{"type": "permission-mode", "permissionMode": "plan"},
		claudeTurn("m1", "r1", "claude-opus-5-5", 3600, map[string]any{"input_tokens": 1000, "output_tokens": 500, "cache_read_input_tokens": 20000,
			"cache_creation": map[string]any{"ephemeral_5m_input_tokens": 100, "ephemeral_1h_input_tokens": 200}}),
		claudeTurn("m1", "r1", "claude-opus-5-5", 3600, map[string]any{"input_tokens": 1000, "output_tokens": 500}),
		claudeTurn("m2", "r2", "anthropic.claude-sonnet-5-20270101", 86400*2, map[string]any{"input_tokens": 5000, "output_tokens": 800, "cache_creation_input_tokens": 400}),
		claudeTurn("m3", "r3", "claude-mystery-9", 86400*5, map[string]any{"input_tokens": 300, "output_tokens": 40}),
		claudeTurn("m4", "r4", "<synthetic>", 100, map[string]any{"input_tokens": 300, "output_tokens": 40}),
		claudeTurn("m5", "r5", "claude-haiku-4-5", 86400*20, map[string]any{"input_tokens": 90000, "output_tokens": 4000}),
		`{"not json`,
	)
}

var claudeRich = `{
 "transcript_path":"{{HOME}}/.claude/projects/slug/sess.jsonl",
 "workspace":{"current_dir":"{{HOME}}/src/proj","project_dir":"{{HOME}}/src/proj","git_worktree":"wt-a"},
 "model":{"id":"claude-opus-5-5","display_name":"Opus 5.5"},
 "effort":{"level":"high"},"fast_mode":true,
 "session_name":"","pr":{"number":42,"review_state":"approved"},
 "agent":{"name":"reviewer"},"output_style":{"name":"Explanatory"},
 "context_window":{"context_window_size":200000,"total_input_tokens":84000,"used_percentage":42.5},
 "cost":{"total_cost_usd":12.04,"total_duration_ms":5400000,"total_lines_added":120,"total_lines_removed":7},
 "prompt_cache":{"caching_observed":true,"warm":true,"expires_at":1793793900},
 "vim":{"mode":"NORMAL"},
 "rate_limits":{"five_hour":{"used_percentage":81.5,"resets_at":1793799000},"seven_day":{"used_percentage":33,"resets_at":1794000000}}
}`

func claudeRepo(w *world) {
	claudeHome(w, ".claude")
	w.git("src/proj", "main", 2)
	w.gitRun("src/proj", "update-ref", "refs/remotes/origin/main", "HEAD~1")
	w.gitRun("src/proj", "config", "branch.main.remote", "origin")
	w.gitRun("src/proj", "config", "branch.main.merge", "refs/heads/main")
	w.write("src/proj/dirty.txt", "x", 0)
}

func init() {
	register(
		golden{name: "claude-rich-color", args: []string{"-claude"}, stdin: claudeRich, setup: claudeRepo, runs: 2},
		golden{name: "claude-rich-plain", args: []string{"-claude", "--no-color"}, stdin: claudeRich, setup: claudeRepo},
		golden{name: "claude-no-color-env", args: []string{"-claude"}, stdin: claudeRich, setup: claudeRepo, env: map[string]string{"NO_COLOR": "1"}},
		golden{name: "claude-width-100", args: []string{"-claude", "--width", "100"}, stdin: claudeRich, setup: claudeRepo},
		golden{name: "claude-width-60", args: []string{"-claude", "--width", "60"}, stdin: claudeRich, setup: claudeRepo},
		golden{name: "claude-width-env", args: []string{"-claude"}, stdin: claudeRich, setup: claudeRepo, env: map[string]string{"CLAUDE_HUD_WIDTH": "30"}},
		golden{name: "claude-json", args: []string{"-claude", "--json"}, stdin: claudeRich, setup: claudeRepo, json: true},
		golden{name: "claude-empty", args: []string{"-claude"}, stdin: "<null>"},
		golden{name: "claude-invalid", args: []string{"-claude"}, stdin: "{nope"},
		golden{name: "claude-minimal", args: []string{"-claude", "--no-color"}, stdin: `{"model":{"id":"claude-x"},"cwd":"/","context_window":{"context_window_size":1000000,"total_input_tokens":2000000}}`},
		golden{
			name: "claude-cached-limits", args: []string{"-claude"},
			stdin: `{"transcript_path":"{{HOME}}/.claude/projects/slug/sess.jsonl","workspace":{"current_dir":"{{HOME}}"},"context_window":{"context_window_size":100,"total_input_tokens":95},"prompt_cache":{"caching_observed":true,"warm":false,"last_miss_cause":{"causes":["ttl_expired"]}}}`,
			setup: func(w *world) {
				claudeHome(w, ".claude")
				w.json(".claude/cache/rate-limits.json", map[string]any{"savedAt": frozenNow - 500, "rate_limits": map[string]any{
					"five_hour": map[string]any{"used_percentage": 90, "resets_at": frozenNow + 900},
					"seven_day": map[string]any{"used_percentage": 12.25, "resets_at": frozenNow + 86400*2 + 7200},
				}}, 500)
			},
		},
		golden{
			name: "claude-one-window-merges-cache", args: []string{"-claude", "--no-color"},
			stdin: `{"workspace":{"current_dir":"{{HOME}}"},"rate_limits":{"seven_day":{"used_percentage":50,"resets_at":1794000000}}}`,
			setup: func(w *world) {
				w.json(".claude/cache/rate-limits.json", map[string]any{"savedAt": frozenNow - 50, "rate_limits": map[string]any{
					"five_hour": map[string]any{"used_percentage": 5, "resets_at": frozenNow + 100},
				}}, 50)
			},
		},
		golden{
			name: "claude-api-spend", args: []string{"-claude"},
			stdin: `{"transcript_path":"{{HOME}}/.claude-api/projects/slug/sess.jsonl","workspace":{"current_dir":"{{HOME}}"},"model":{"display_name":"Sonnet"},
"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":1794000000},"spend_limit":{"used_percentage":75,"resets_at":1794000000,"used_usd":15,"limit_usd":20,"period":"month"}}}`,
			setup: func(w *world) {
				claudeHome(w, ".claude-api")
				w.write(".claude-api/key.sh", "#!/bin/sh\n", 0)
			},
		},
		golden{
			name: "claude-gateway", args: []string{"-claude", "--no-color"},
			stdin: `{"transcript_path":"{{HOME}}/.claude-proxy/projects/slug/sess.jsonl","pr":{"number":7,"kind":"mr","review_state":"draft"},"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":1794000000}}}`,
			setup: func(w *world) {
				claudeHome(w, ".claude-proxy")
				w.write(".claude-proxy/.apiendpoint", "endpoint=x\n", 0)
			},
		},
		golden{
			name: "claude-enterprise", args: []string{"-claude", "--no-color"},
			stdin: `{"transcript_path":"{{HOME}}/.claude/projects/slug/sess.jsonl","pr":{"number":8,"review_state":"changes_requested"},"cost":{"total_cost_usd":0.004},"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":1794000000}}}`,
			setup: func(w *world) {
				claudeHome(w, ".claude")
				w.json(".claude/.credentials.json", map[string]any{"claudeAiOauth": map[string]any{"accessToken": "x", "subscriptionType": "enterprise"}}, 0)
			},
		},
		golden{
			name: "claude-settings-helper", args: []string{"-claude", "--no-color"},
			stdin: `{"workspace":{"current_dir":"{{HOME}}/p","project_dir":"{{HOME}}/p"}}`,
			setup: func(w *world) {
				w.json("p/.claude/settings.json", map[string]any{"apiKeyHelper": "x.sh"}, 0)
			},
		},
		golden{
			name: "claude-detached", args: []string{"-claude", "--no-color"},
			stdin: `{"workspace":{"current_dir":"{{HOME}}/src/proj"}}`,
			setup: func(w *world) {
				w.git("src/proj", "main", 1)
				w.gitRun("src/proj", "checkout", "-q", "--detach")
			},
		},
		golden{
			name: "claude-grows", args: []string{"-claude", "--no-color"}, runs: 2,
			env:   map[string]string{"CLAUDE_USAGE_TTL_S": "0"},
			stdin: `{"transcript_path":"{{HOME}}/.claude/projects/slug/sess.jsonl","session_name":""}`,
			setup: func(w *world) { claudeHome(w, ".claude") },
			between: func(w *world) {
				appendTo(w, ".claude/projects/slug/sess.jsonl",
					claudeTurn("m1", "r1", "claude-opus-5-5", 3600, map[string]any{"input_tokens": 9999}),
					claudeTurn("m9", "r9", "claude-opus-5-5", 30, map[string]any{"input_tokens": 700000, "output_tokens": 90000}),
					map[string]any{"type": "custom-title", "customTitle": "Custom title wins"},
					map[string]any{"type": "permission-mode", "permissionMode": "bypassPermissions"})
			},
		},
		golden{name: "usage-plain", args: []string{"-claude-usage"}, stdin: "<null>", setup: func(w *world) { claudeHome(w, ".claude") }},
		golden{name: "usage-color", args: []string{"-claude-usage", "--color"}, stdin: "<null>", setup: func(w *world) { claudeHome(w, ".claude") }},
		golden{name: "usage-week-exact", args: []string{"-claude-usage", "--window", "week", "--no-approx"}, stdin: "<null>", setup: func(w *world) { claudeHome(w, ".claude") }},
		golden{name: "usage-month", args: []string{"-claude-usage", "--window", "month"}, stdin: "<null>", setup: func(w *world) { claudeHome(w, ".claude") }},
		golden{name: "usage-home-flag", args: []string{"-claude-usage", "--home", "{{HOME}}/elsewhere"}, stdin: "<null>", setup: func(w *world) { claudeHome(w, "elsewhere") }},
		golden{name: "usage-json", args: []string{"-claude-usage", "--json"}, stdin: "<null>", setup: func(w *world) { claudeHome(w, ".claude") }, json: true},
		golden{
			name: "usage-validate-nocreds", args: []string{"-claude-usage", "--validate"}, stdin: "<null>",
			setup: func(w *world) { claudeHome(w, ".claude") },
		},
		golden{
			name: "usage-validate-api", args: []string{"-claude-usage", "--validate"}, stdin: "<null>",
			setup: func(w *world) {
				claudeHome(w, ".claude")
				w.write(".claude/.apikey", "x", 0)
			},
		},
		golden{
			name: "usage-validate-cached", args: []string{"-claude-usage", "--validate"}, stdin: "<null>",
			setup: func(w *world) {
				claudeHome(w, ".claude")
				w.json(".claude/cache/rate-limits.json", map[string]any{"savedAt": frozenNow - 500, "rate_limits": map[string]any{
					"seven_day": map[string]any{"used_percentage": 12.25, "resets_at": frozenNow + 86400*2 + 7200},
				}}, 500)
			},
		},
		golden{
			name: "usage-stdin-payload", args: []string{"-claude-usage", "--json"}, json: true,
			stdin: `{"transcript_path":"{{HOME}}/.claude-work/projects/slug/sess.jsonl","rate_limits":{"seven_day":{"used_percentage":50,"resets_at":1794000000}}}`,
			setup: func(w *world) { claudeHome(w, ".claude-work") },
		},
	)
}
