package main

func cursorWorld(w *world) {
	w.git("src/proj", "feat/x", 1)
	w.json(".cursor/usage-cache.json", map[string]any{
		"retrieved_at": frozenNow - 10, "cursor_used_pct": 25, "other_used_pct": 90,
		"billing_cycle_end": (frozenNow + 86400*3 + 3600*2 + 60) * 1000,
	}, 0)
	w.json(".cursor/session-cost-cache.json", map[string]any{
		"sess-1": map[string]any{"cents": 2.8, "events": 3, "checked_at": frozenNow - 5},
		"sess-2": map[string]any{"cents": 0.05, "events": 1, "checked_at": frozenNow - 5},
		"sess-3": map[string]any{"cents": 34512, "events": 9, "checked_at": frozenNow - 5},
		"sess-4": map[string]any{"cents": 512, "events": 9, "checked_at": frozenNow - 5},
		"sess-0": map[string]any{"cents": 0, "events": 0, "checked_at": frozenNow - 5},
	}, 0)
}

func cursorCase(name, stdin string, setup func(*world)) golden {
	if setup == nil {
		setup = cursorWorld
	}
	return golden{name: "cursor-" + name, args: []string{"-cursor"}, stdin: stdin, setup: setup}
}

func init() {
	register(
		cursorCase("rich", `{"model":{"id":"gpt-5.6","display_name":"GPT 5.6","param_summary":"(Extra High)","max_mode":true},"autorun":true,"vim":{"mode":"NORMAL"},"worktree":{"name":"wt1"},"workspace":{"current_dir":"{{HOME}}/src/proj"},"context_window":{"used_percentage":55.9},"session_id":"sess-1"}`, nil),
		cursorCase("cursor-model", `{"model":{"id":"composer-2","display_name":"Composer 2","param_summary":"Fast"},"cwd":"{{HOME}}/src/proj","context_window":{"used_percentage":85},"session_id":"sess-2"}`, nil),
		cursorCase("param-in-name", `{"model":{"id":"default","display_name":"Extra High Model","param_summary":"Extra High"},"cwd":"{{HOME}}","context_window":{"used_percentage":0},"session_id":"sess-3"}`, nil),
		cursorCase("over-100", `{"model":{"display_name":"X"},"cwd":"/","context_window":{"used_percentage":250},"session_id":"sess-4"}`, nil),
		cursorCase("fast-true", `{"model":{"id":"m","display_name":"M","fast":true},"cwd":"{{HOME}}","session_id":"sess-0"}`, nil),
		cursorCase("fast-false-ignored", `{"model":{"id":"m","display_name":"M","fast":false},"cwd":"{{HOME}}","session_id":"sess-0"}`, nil),
		cursorCase("fast-str-off", `{"model":{"id":"m","display_name":"M","fast_mode":"disabled"},"cwd":"{{HOME}}","session_id":"sess-0"}`, nil),
		cursorCase("fast-param", `{"model":{"id":"m","display_name":"M","parameters":[{"id":"other","value":"x"},{"id":"fast","value":false}]},"cwd":"{{HOME}}","session_id":"sess-0"}`, nil),
		cursorCase("fast-config", `{"model":{"id":"m","display_name":"M"},"cwd":"{{HOME}}","session_id":"sess-0"}`, func(w *world) {
			cursorWorld(w)
			w.json(".cursor/cli-config.json", map[string]any{
				"selectedModel":   map[string]any{"modelId": "m", "parameters": []any{map[string]any{"id": "fast", "value": "true"}}},
				"modelParameters": map[string]any{},
			}, 0)
		}),
		cursorCase("fast-config-per-model", `{"model":{"id":"m","display_name":"M"},"cwd":"{{HOME}}","session_id":"sess-0"}`, func(w *world) {
			cursorWorld(w)
			w.json(".cursor/cli-config.json", map[string]any{
				"selectedModel":   map[string]any{"modelId": "other", "parameters": []any{map[string]any{"id": "fast", "value": "true"}}},
				"modelParameters": map[string]any{"m": []any{map[string]any{"id": "fast", "value": "off"}}},
			}, 0)
		}),
		cursorCase("invalid", "{nope", nil),
		cursorCase("empty", "", nil),
		cursorCase("null", "null", nil),
		cursorCase("no-caches", `{"model":{"id":"m","display_name":"M"},"cwd":"{{HOME}}"}`, func(w *world) {}),
		cursorCase("quota-soon", `{"model":{"id":"grok-4","display_name":"G"},"cwd":"{{HOME}}","session_id":"sess-0"}`, func(w *world) {
			w.json(".cursor/usage-cache.json", map[string]any{"retrieved_at": frozenNow, "cursor_used_pct": 100, "other_used_pct": 0, "billing_cycle_end": (frozenNow - 5) * 1000}, 0)
			w.json(".cursor/session-cost-cache.json", map[string]any{"sess-0": map[string]any{"cents": 0, "checked_at": frozenNow}}, 0)
		}),
		cursorCase("quota-minutes", `{"model":{"id":"vega","display_name":"V"},"cwd":"{{HOME}}"}`, func(w *world) {
			w.json(".cursor/usage-cache.json", map[string]any{"retrieved_at": frozenNow, "cursor_used_pct": 79, "other_used_pct": 21, "billing_cycle_end": (frozenNow + 125) * 1000}, 0)
		}),
		cursorCase("quota-hours", `{"model":{"display_name":"V"},"cwd":"{{HOME}}"}`, func(w *world) {
			w.json(".cursor/usage-cache.json", map[string]any{"retrieved_at": frozenNow, "cursor_used_pct": 0, "other_used_pct": 85, "billing_cycle_end": (frozenNow + 7200) * 1000}, 0)
		}),
		cursorCase("quota-no-end", `{"model":{"id":"x","display_name":"V"},"cwd":"{{HOME}}"}`, func(w *world) {
			w.json(".cursor/usage-cache.json", map[string]any{"retrieved_at": frozenNow, "cursor_used_pct": 10, "other_used_pct": 10}, 0)
		}),
		cursorCase("quota-null", `{"model":{"id":"x","display_name":"V"},"cwd":"{{HOME}}"}`, func(w *world) {
			w.json(".cursor/usage-cache.json", map[string]any{"retrieved_at": frozenNow, "cursor_used_pct": nil, "other_used_pct": 10}, 0)
		}),
	)
}
