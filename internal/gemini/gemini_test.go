package gemini

import (
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pbFieldBytes(fieldNum uint64, val []byte) []byte {
	var out []byte
	out = binary.AppendUvarint(out, (fieldNum<<3)|2)
	out = binary.AppendUvarint(out, uint64(len(val)))
	return append(out, val...)
}

func pbFieldString(fieldNum uint64, s string) []byte {
	return pbFieldBytes(fieldNum, []byte(s))
}

func TestEffortAndCleanModelName(t *testing.T) {
	cases := []struct {
		raw       string
		modelObj  any
		wantClean string
		wantEff   string
	}{
		{"Gemini 4 Neon (High)", map[string]any{"effort": "high"}, "Gemini 4 Neon", "high"},
		{"Gemini 4 Neon (XHigh)", map[string]any{"effort": "xhigh"}, "Gemini 4 Neon", "xhigh"},
		{"Gemini 4 Neon (XHigh)", nil, "Gemini 4 Neon", "xhigh"},
		{"Gemini 4 Hydrogen (XHigh)", nil, "Gemini 4 Hydrogen", "xhigh"},
		{"Gemini 4 Carbon (Max)", nil, "Gemini 4 Carbon", "max"},
		{"Gemini 4 Carbon (Minimal)", nil, "Gemini 4 Carbon", "minimal"},
		{"Orchestrator (Neon)", nil, "Orchestrator (Neon)", ""},
		{"Claude Opus 5.5 (High)", nil, "Claude Opus 5.5", "high"},
	}
	for _, tc := range cases {
		if got := cleanModelName(tc.raw); got != tc.wantClean {
			t.Errorf("cleanModelName(%q) = %q, want %q", tc.raw, got, tc.wantClean)
		}
		if got := modelEffort(tc.modelObj, tc.raw); got != tc.wantEff {
			t.Errorf("modelEffort(%v, %q) = %q, want %q", tc.modelObj, tc.raw, got, tc.wantEff)
		}
	}
}

func TestRenderFromStateNeonXHighAndOrchestratorQuota(t *testing.T) {
	home := t.TempDir()
	now := 1793793600.0

	xhighPayload := []byte(`{
		"model":{"id":"Gemini 4 Neon (XHigh)","display_name":"Gemini 4 Neon (XHigh)","effort":"xhigh"},
		"workspace":{"current_dir":"/work/repo"},
		"agent_state":"idle",
		"context_window":{"total_input_tokens":100000,"total_output_tokens":10000,"context_window_size":1048576},
		"quota":{
			"3p-5h":{"remaining_fraction":1.0},
			"3p-weekly":{"remaining_fraction":1.0},
			"gemini-5h":{"remaining_fraction":0.8,"reset_in_seconds":3600},
			"gemini-weekly":{"remaining_fraction":0.35,"reset_in_seconds":86400}
		}
	}`)
	out := renderFromState(xhighPayload, home, false, 200, now)
	if !strings.Contains(out, "[Gemini 4 Neon] xhigh") {
		t.Fatalf("expected deduplicated xhigh header, got:\n%s", out)
	}
	if strings.Contains(out, "(XHigh)") {
		t.Fatalf("unexpected duplicated (XHigh) in header:\n%s", out)
	}
	if !strings.Contains(out, "80% rem") || !strings.Contains(out, "35% rem") {
		t.Fatalf("expected gemini quota pool for Neon, got:\n%s", out)
	}

	orchPayload := []byte(`{
		"model":{"id":"Orchestrator (Neon)","display_name":"Orchestrator (Neon)"},
		"workspace":{"current_dir":"/work/repo"},
		"agent_state":"idle",
		"context_window":{"total_input_tokens":100000,"total_output_tokens":10000,"context_window_size":1048576},
		"quota":{
			"3p-5h":{"remaining_fraction":1.0},
			"3p-weekly":{"remaining_fraction":1.0},
			"gemini-5h":{"remaining_fraction":0.8,"reset_in_seconds":3600},
			"gemini-weekly":{"remaining_fraction":0.35,"reset_in_seconds":86400}
		}
	}`)
	out = renderFromState(orchPayload, home, false, 200, now)
	if !strings.Contains(out, "[Orchestrator (Neon)]") {
		t.Fatalf("expected Orchestrator (Neon) header, got:\n%s", out)
	}
	if !strings.Contains(out, "80% rem") || !strings.Contains(out, "35% rem") {
		t.Fatalf("expected gemini quota pool (not 3p) for Orchestrator (Neon), got:\n%s", out)
	}

	claudePayload := []byte(`{
		"model":{"id":"Claude Opus 5.5 (High)","display_name":"Claude Opus 5.5 (High)","effort":"high"},
		"workspace":{"current_dir":"/work/repo"},
		"agent_state":"idle",
		"quota":{
			"3p-5h":{"remaining_fraction":0.9,"reset_in_seconds":3600},
			"3p-weekly":{"remaining_fraction":0.7,"reset_in_seconds":86400},
			"gemini-5h":{"remaining_fraction":0.2},
			"gemini-weekly":{"remaining_fraction":0.1}
		}
	}`)
	out = renderFromState(claudePayload, home, false, 200, now)
	if !strings.Contains(out, "90% rem") || !strings.Contains(out, "70% rem") {
		t.Fatalf("expected 3p quota pool for Claude, got:\n%s", out)
	}
}

func TestEstimateCostNeonTiers(t *testing.T) {
	proCost := estimateCost("Gemini 3.1 Pro (High)", 1_000_000, 1_000_000, 0)
	flashCost := estimateCost("Gemini 3.8 Flash (High)", 1_000_000, 1_000_000, 0)

	for _, model := range []string{
		"Gemini 4 Neon (High)",
		"Gemini 4 Neon (XHigh)",
		"gemini-4-neon-high",
		"Gemini 4 Carbon (High)",
		"Orchestrator (Neon)",
		"Orchestrator (Carbon)",
		"Orchestrator (Argon)",
	} {
		if got := estimateCost(model, 1_000_000, 1_000_000, 0); got != proCost {
			t.Errorf("estimateCost(%q) = %v, want pro tier %v", model, got, proCost)
		}
	}
	if got := estimateCost("Gemini 4 Hydrogen (High)", 1_000_000, 1_000_000, 0); got != flashCost {
		t.Errorf("estimateCost(Hydrogen) = %v, want flash tier %v", got, flashCost)
	}
}

func TestExtractModelFromGenMetadataProtobuf(t *testing.T) {
	// Mimic a real AGY idx=18 blob where field 1 carries a huge prompt naming
	// longer subagent models (gemini-4-hydrogen-tiered-xhigh, gemini-3.5-flash-lite)
	// while field 3 -> 28 carries the actual model slug and field 1 -> 19/21 carry
	// the turn metadata.
	f1 := append(
		pbFieldString(2, "subagents: gemini-3.5-flash-lite gemini-4-hydrogen-tiered-xhigh gemini-3.1-pro-preview"),
		pbFieldString(19, "gemini-4-neon")...,
	)
	f1 = append(f1, pbFieldString(21, "Gemini 4 Neon (High)")...)
	f3 := append(
		pbFieldString(1, "subagent table gemini-4-hydrogen-tiered-xhigh"),
		pbFieldString(28, "gemini-4-neon-high")...,
	)
	fullRow := append(pbFieldBytes(1, f1), pbFieldBytes(3, f3)...)

	if got := extractModelFromGenMetadata([][]byte{fullRow}); got != "gemini-4-neon-high" {
		t.Fatalf("fullRow model = %q, want gemini-4-neon-high", got)
	}

	// Row without field 3 (typical per-turn row) should pick field 1 -> 21.
	turnRow := pbFieldBytes(1, f1)
	if got := extractModelFromGenMetadata([][]byte{turnRow}); got != "Gemini 4 Neon (High)" {
		t.Fatalf("turnRow model = %q, want Gemini 4 Neon (High)", got)
	}

	// Row with only field 1 -> 19 (older AGY DBs).
	oldF1 := pbFieldString(19, "gemini-4-neon")
	oldRow := pbFieldBytes(1, oldF1)
	if got := extractModelFromGenMetadata([][]byte{oldRow}); got != "gemini-4-neon" {
		t.Fatalf("oldRow model = %q, want gemini-4-neon", got)
	}

	// Non-Gemini model in field 3 -> 28 (e.g. Claude / Orchestrator).
	orchRow := pbFieldBytes(3, pbFieldString(28, "gemini-pro-orchestrator-neon"))
	if got := extractModelFromGenMetadata([][]byte{orchRow}); got != "gemini-pro-orchestrator-neon" {
		t.Fatalf("orchRow model = %q, want gemini-pro-orchestrator-neon", got)
	}

	// Legacy non-protobuf fixture falls back to regex.
	legacy := []byte("\x00gemini-3.1-pro\x00 and gemini-2-x")
	if got := extractModelFromGenMetadata([][]byte{legacy}); got != "gemini-3.1-pro" {
		t.Fatalf("legacy model = %q, want gemini-3.1-pro", got)
	}
}

func TestDiskFreshConversationFallsBackToSettingsOrAGY(t *testing.T) {
	home := t.TempDir()
	now := 1793793600.0
	convDir := filepath.Join(home, "antigravity-cli", "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(convDir, "fresh-conv.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`create table steps (idx integer primary key, step_type integer, step_payload blob)`,
		`create table gen_metadata (idx integer primary key, data blob)`,
		`create table trajectory_metadata_blob (data blob)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	// Without settings.json, render [AGY] rather than [AGY agy].
	snap := collectDisk(home, "", now)
	out := renderDiskSnap(snap, home, false, 0, now)
	if !strings.HasPrefix(out, "[AGY] ") {
		t.Fatalf("expected [AGY] without settings model, got:\n%s", out)
	}
	if strings.Contains(out, "[AGY agy]") {
		t.Fatalf("must not render [AGY agy], got:\n%s", out)
	}

	// With settings.json selecting Gemini 4 Neon (XHigh), fall back to it.
	settingsPath := filepath.Join(home, "antigravity-cli", "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"model":"Gemini 4 Neon (XHigh)"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	snap = collectDisk(home, "", now)
	out = renderDiskSnap(snap, home, false, 0, now)
	if !strings.HasPrefix(out, "[AGY Gemini 4 Neon] xhigh ") {
		t.Fatalf("expected settings fallback [AGY Gemini 4 Neon] xhigh, got:\n%s", out)
	}
}

func TestAdaptDoesNotClobberQuotaCacheWithNA(t *testing.T) {
	home := t.TempDir()
	realRender := "[Gemini 4 Neon] high\nContext 0%\nQuota 5h ████████░░ 80% rem"
	got := adapt(home, realRender)
	if !strings.Contains(got, "80% rem") {
		t.Fatalf("expected real quota, got:\n%s", got)
	}

	startupRender := "[AGY]\nContext 0%\nQuota n/a"
	got = adapt(home, startupRender)
	if !strings.Contains(got, "80% rem") {
		t.Fatalf("expected cached quota to survive startup Quota n/a, got:\n%s", got)
	}
	cached, err := os.ReadFile(filepath.Join(home, "hud", "tui-quota.line"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cached), "80% rem") {
		t.Fatalf("tui-quota.line was clobbered: %q", string(cached))
	}
}
