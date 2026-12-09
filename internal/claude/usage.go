// Package claude renders the Claude Code statusline and the claude-usage report.
package claude

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/swarupsengupta2007/agent-statusline/internal/hud"
)

const (
	cacheVersion = 3
	// Last rate_limits block Claude Code put on the statusline stdin, kept per
	// profile by the statusline. It anchors the seven_day window with no
	// credentials and no network call on the hot path.
	rateLimitsCache = "rate-limits.json"
	usageAPIURL     = "https://api.anthropic.com/api/oauth/usage"
	usageAPIBeta    = "oauth-2025-04-20"
	usageAPITimeout = 5 * time.Second
	sevenDays       = 7 * 24 * 3600.0

	cacheReadMult   = 0.10
	cacheWrite5mMul = 1.25
	cacheWrite1hMul = 2.00

	// Ledger granularity, in UTC minutes. 15 divides every real UTC offset, so a
	// local-midnight month boundary lands exactly on a slot edge; the seven_day
	// reset lands on :59:59, costing at most one second of misattribution.
	slotMinutes = 15

	// Duplicate usage blocks (same message.id + requestId) sit 1-2 lines apart
	// when one API response is split across transcript entries. A short rolling
	// window drops them and keeps the incremental scan O(1) in memory.
	dedupeWindow = 256
	// How many of those keys survive into the cache, so a pair split across the
	// resume offset is still recognised on the next pass.
	dedupeCarry = 64

	defaultPriceIn  = 3.00
	defaultPriceOut = 15.00
)

// periodTTL skips the filesystem entirely when the ledger is this fresh. Rescans
// are already incremental; this keeps a busy statusline from stat-ing every
// transcript on every render.
func periodTTL() float64 {
	if f, err := strconv.ParseFloat(os.Getenv("CLAUDE_USAGE_TTL_S"), 64); err == nil {
		return f
	}
	return 30.0
}

// ---------------------------------------------------------------------------
// Pricing
// ---------------------------------------------------------------------------

type modelPrice struct {
	in        float64
	out       float64
	cacheRead float64 // 0 uses in * cacheReadMult
}

func (p modelPrice) cacheReadRate() float64 {
	if p.cacheRead > 0 {
		return p.cacheRead
	}
	return p.in * cacheReadMult
}

// Public API prices per 1M tokens (Anthropic first-party rates as of Oct 2026).
// Subscription plans are NOT billed this way: every derived figure is an estimate.
var apiPrices = map[string]modelPrice{
	"claude-fable-5-1":  {in: 10.00, out: 50.00, cacheRead: 0.25},
	"claude-mythos-5-1": {in: 10.00, out: 50.00, cacheRead: 0.25},
	"claude-fable-5":    {in: 10.00, out: 50.00},
	"claude-mythos-5":   {in: 10.00, out: 50.00},
	"claude-opus-5-5":   {in: 4.00, out: 20.00, cacheRead: 0.20},
	"claude-opus-5":     {in: 5.00, out: 25.00},
	"claude-opus-4-8":   {in: 5.00, out: 25.00},
	"claude-opus-4-7":   {in: 5.00, out: 25.00},
	"claude-opus-4-6":   {in: 5.00, out: 25.00},
	"claude-sonnet-5-5": {in: 2.00, out: 10.00, cacheRead: 0.20},
	"claude-sonnet-5":   {in: 2.00, out: 10.00},
	"claude-sonnet-4-6": {in: 3.00, out: 15.00},
	"claude-haiku-5-5":  {in: 0.10, out: 0.50},
	"claude-haiku-4-5":  {in: 1.00, out: 5.00},
}

// Longest key first so claude-opus-5-5 wins over claude-opus-5.
var apiPriceKeys = func() []string {
	keys := make([]string, 0, len(apiPrices))
	for k := range apiPrices {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}()

func priceForModel(model string, _ float64) (modelPrice, bool) {
	slug := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(slug, '/'); i >= 0 {
		slug = slug[i+1:]
	}
	if strings.HasPrefix(slug, "anthropic.") {
		slug = slug[len("anthropic."):]
	}
	key := ""
	if _, ok := apiPrices[slug]; ok {
		key = slug
	} else {
		for _, cand := range apiPriceKeys {
			if strings.HasPrefix(slug, cand) || strings.Contains(slug, cand) {
				key = cand
				break
			}
		}
	}
	if key == "" {
		return modelPrice{in: defaultPriceIn, out: defaultPriceOut}, false
	}
	return apiPrices[key], true
}

func nonneg(v any) int64 {
	return max(0, hud.I(v))
}

// estimateEntryUSD prices one assistant turn's usage block.
//
// Claude's input_tokens is already the UNCACHED remainder: the total prompt is
// input + cache_creation + cache_read. Cache writes are split 5m/1h when the
// transcript records the breakdown, because the multipliers differ.
func estimateEntryUSD(usage map[string]any, model string, when float64) (float64, int64, bool) {
	p, known := priceForModel(model, when)
	uncached := nonneg(usage["input_tokens"])
	cacheRead := nonneg(usage["cache_read_input_tokens"])
	out := nonneg(usage["output_tokens"])

	var w5, w1h int64
	if created, ok := usage["cache_creation"].(map[string]any); ok {
		w5 = nonneg(created["ephemeral_5m_input_tokens"])
		w1h = nonneg(created["ephemeral_1h_input_tokens"])
	}
	if rest := nonneg(usage["cache_creation_input_tokens"]) - w5 - w1h; rest > 0 {
		// Unattributed writes default to the 5-minute TTL.
		w5 += rest
	}
	usd := (float64(uncached)*p.in +
		float64(cacheRead)*p.cacheReadRate() +
		float64(w5)*p.in*cacheWrite5mMul +
		float64(w1h)*p.in*cacheWrite1hMul +
		float64(out)*p.out) / 1_000_000.0
	return usd, uncached + cacheRead + w5 + w1h + out, known
}

// ---------------------------------------------------------------------------
// Profile resolution
// ---------------------------------------------------------------------------

// resolveHome prefers transcript_path (<home>/projects/<slug>/<session>.jsonl):
// it comes from the running profile itself, so it beats the environment.
func resolveHome(payload map[string]any) string {
	if tp, _ := payload["transcript_path"].(string); tp != "" {
		parent := filepath.Dir(filepath.Dir(tp))
		if filepath.Base(parent) == "projects" {
			return filepath.Dir(parent)
		}
	}
	if env := os.Getenv("CLAUDE_CONFIG_DIR"); env != "" {
		return hud.ExpandUser(env)
	}
	return filepath.Join(hud.Home(), ".claude")
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

const managedSettings = "/etc/claude-code/managed-settings.json"

// settingsAuth reads the settings layers Claude Code merges. apiKeyHelper is a
// script that prints a key, so it bills like key.sh; with ANTHROPIC_BASE_URL
// beside it the key is a gateway's.
func settingsAuth(home, projectDir string) string {
	paths := []string{managedSettings, filepath.Join(home, "settings.json"), filepath.Join(home, "settings.local.json")}
	if projectDir != "" {
		paths = append(paths,
			filepath.Join(projectDir, ".claude", "settings.json"),
			filepath.Join(projectDir, ".claude", "settings.local.json"))
	}
	helper, key, gateway := false, false, false
	for _, p := range paths {
		cfg, ok := hud.ReadJSON(p).(map[string]any)
		if !ok {
			continue
		}
		if s, ok := cfg["apiKeyHelper"].(string); ok && strings.TrimSpace(s) != "" {
			helper = true
		}
		env := hud.Obj(cfg["env"])
		key = key || hud.Truthy(env["ANTHROPIC_API_KEY"])
		gateway = gateway || hud.Truthy(env["ANTHROPIC_AUTH_TOKEN"]) || hud.Truthy(env["ANTHROPIC_BASE_URL"])
	}
	switch {
	case gateway:
		return "gateway"
	case helper || key:
		return "api_key"
	}
	return ""
}

// enterprisePlan reports a Claude Enterprise seat, which runs on credits rather
// than 5h / weekly windows. The plan comes from .credentials.json, else from the
// account in .claude.json; the personal ~/.claude keeps that one level up.
func enterprisePlan(home string) bool {
	cred := hud.Obj(hud.ReadJSON(filepath.Join(home, ".credentials.json")))
	if sub, ok := hud.Obj(cred["claudeAiOauth"])["subscriptionType"].(string); ok && sub != "" {
		return strings.ToLower(sub) == "enterprise"
	}
	for _, p := range []string{
		filepath.Join(home, ".claude.json"),
		filepath.Join(filepath.Dir(home), filepath.Base(home)+".json"),
	} {
		cfg := hud.Obj(hud.ReadJSON(p))
		if org, ok := hud.Obj(cfg["oauthAccount"])["organizationType"].(string); ok && org != "" {
			return strings.ToLower(org) == "claude_enterprise"
		}
	}
	return false
}

// authMode is how this profile is billed: "gateway", "api_key", "enterprise" or
// "subscription". In order: the files claude-launcher dispatches on, the settings
// layers, the process env, then an Enterprise seat. Only the subscription has 5h
// / weekly windows; every caller drops them for the other three.
func authMode(home, projectDir string) string {
	if exists(filepath.Join(home, ".apiendpoint")) {
		return "gateway"
	}
	if exists(filepath.Join(home, "key.sh")) || exists(filepath.Join(home, ".apikey")) {
		return "api_key"
	}
	if s := settingsAuth(home, projectDir); s != "" {
		return s
	}
	if os.Getenv("ANTHROPIC_AUTH_TOKEN") != "" || os.Getenv("ANTHROPIC_BASE_URL") != "" {
		return "gateway"
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		return "api_key"
	}
	if enterprisePlan(home) {
		return "enterprise"
	}
	return "subscription"
}

// profileHasOAuth inspects only the presence of a token, never its value.
func profileHasOAuth(home string) bool {
	cred := hud.Obj(hud.ReadJSON(filepath.Join(home, ".credentials.json")))
	token, _ := hud.Obj(cred["claudeAiOauth"])["accessToken"].(string)
	return token != ""
}

// ---------------------------------------------------------------------------
// Rate limits
// ---------------------------------------------------------------------------

type window struct {
	UsedPercentage float64  `json:"used_percentage"`
	ResetsAt       float64  `json:"resets_at"`
	UsedUSD        *float64 `json:"used_usd,omitempty"`
	LimitUSD       *float64 `json:"limit_usd,omitempty"`
	Period         string   `json:"period,omitempty"`
}

type rateLimits struct {
	FiveHour   *window `json:"five_hour,omitempty"`
	SevenDay   *window `json:"seven_day,omitempty"`
	SpendLimit *window `json:"spend_limit,omitempty"`
	// SavedAt is set only on what loadRateLimits returns.
	SavedAt float64 `json:"-"`
}

func (r rateLimits) empty() bool {
	return r.FiveHour == nil && r.SevenDay == nil && r.SpendLimit == nil
}

func parseWindow(v any) *window {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	pct, ok1 := hud.Num(m["used_percentage"])
	reset, ok2 := hud.Num(m["resets_at"])
	if !ok1 || !ok2 {
		return nil
	}
	return &window{UsedPercentage: pct, ResetsAt: reset}
}

// sanitizeRateLimits keeps only well-formed windows from a rate_limits block.
func sanitizeRateLimits(raw any) rateLimits {
	m := hud.Obj(raw)
	out := rateLimits{FiveHour: parseWindow(m["five_hour"]), SevenDay: parseWindow(m["seven_day"])}
	if win := parseWindow(m["spend_limit"]); win != nil {
		spend := hud.Obj(m["spend_limit"])
		if f, ok := hud.Num(spend["used_usd"]); ok {
			win.UsedUSD = &f
		}
		if f, ok := hud.Num(spend["limit_usd"]); ok {
			win.LimitUSD = &f
		}
		if s, ok := spend["period"].(string); ok {
			win.Period = s
		}
		out.SpendLimit = win
	}
	return out
}

func rateLimitsCachePath(home string) string {
	return filepath.Join(home, "cache", rateLimitsCache)
}

// saveRateLimits persists the payload's windows; it rewrites only on change.
func saveRateLimits(home string, limits rateLimits, now float64) {
	if limits.empty() {
		return
	}
	raw, err := json.Marshal(limits)
	if err != nil {
		return
	}
	var want any
	_ = json.Unmarshal(raw, &want)
	if cached, ok := hud.ReadJSON(rateLimitsCachePath(home)).(map[string]any); ok {
		if reflect.DeepEqual(cached["rate_limits"], want) {
			return
		}
	}
	blob, err := json.Marshal(map[string]any{"savedAt": now, "rate_limits": limits})
	if err != nil {
		return
	}
	_ = hud.AtomicWrite(rateLimitsCachePath(home), blob)
}

// loadRateLimits returns the cached windows whose reset is still ahead.
//
// Claude Code only sends rate_limits after a session's first API response, so
// this is what a fresh session shows. It is per profile, so a second OAuth
// account on the same box never lends its window to this one.
func loadRateLimits(home string, now float64) rateLimits {
	blob, ok := hud.ReadJSON(rateLimitsCachePath(home)).(map[string]any)
	if !ok {
		return rateLimits{}
	}
	out := sanitizeRateLimits(blob["rate_limits"])
	for _, win := range []**window{&out.FiveHour, &out.SevenDay, &out.SpendLimit} {
		if *win != nil && (*win).ResetsAt <= now {
			*win = nil
		}
	}
	if !out.empty() {
		out.SavedAt = hud.F(blob["savedAt"])
	}
	return out
}

// fetchLiveUsage calls GET /api/oauth/usage with the profile's own token. Only
// --validate is allowed to spend this round trip; the render path must not.
func fetchLiveUsage(home string) map[string]any {
	cred := filepath.Join(home, ".credentials.json")
	blob, ok := hud.ReadJSON(cred).(map[string]any)
	if !ok {
		return map[string]any{"error": "no readable " + cred}
	}
	token, _ := hud.Obj(blob["claudeAiOauth"])["accessToken"].(string)
	if token == "" {
		return map[string]any{"error": "no OAuth accessToken (API-key or proxy profile?)"}
	}
	req, err := http.NewRequest(http.MethodGet, usageAPIURL, nil)
	if err != nil {
		return map[string]any{"error": "request"}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", usageAPIBeta)
	resp, err := (&http.Client{Timeout: usageAPITimeout}).Do(req)
	if err != nil {
		return map[string]any{"error": "network"}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return map[string]any{"error": fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return map[string]any{"error": "network"}
	}
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return map[string]any{"error": "invalid JSON"}
	}
	return out
}

// ---------------------------------------------------------------------------
// Windows
// ---------------------------------------------------------------------------

func parseISOUTC(v any) (float64, bool) {
	s, _ := v.(string)
	return hud.ParseISO(s, time.UTC)
}

func monthBounds(now float64) (float64, float64) {
	t := hud.LocalFixed(now)
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	return float64(start.Unix()), float64(start.AddDate(0, 1, 0).Unix())
}

func calendarWeekBounds(now float64) (float64, float64) {
	t := hud.LocalFixed(now)
	wd := (int(t.Weekday()) + 6) % 7
	start := time.Date(t.Year(), t.Month(), t.Day()-wd, 0, 0, 0, 0, t.Location())
	return float64(start.Unix()), float64(start.AddDate(0, 0, 7).Unix())
}

// weekBounds decides which seven days "wk" means. On a subscription it is the
// seven_day quota window, so local $ lines up with the percentage the API
// reports. An API-key or gateway profile has no quota window, so an arbitrary
// anchor would be noise: use the local calendar week.
func weekBounds(now float64, resetAt *float64, oauth bool) (float64, float64, string) {
	if !oauth {
		s, e := calendarWeekBounds(now)
		return s, e, "calendar_week"
	}
	if resetAt != nil && now < *resetAt && *resetAt <= now+sevenDays {
		return *resetAt - sevenDays, *resetAt, "api_reset"
	}
	return now - sevenDays, now, "rolling_7d"
}

// ---------------------------------------------------------------------------
// Transcript scan (incremental, slot-bucketed)
// ---------------------------------------------------------------------------

func slotKey(epoch float64) string {
	t := hud.Epoch(epoch).UTC()
	return t.Format("20060102T15") + fmt.Sprintf("%02d", t.Minute()/slotMinutes*slotMinutes)
}

func slotStart(key string) (float64, bool) {
	t, err := time.Parse("20060102T1504", key)
	if err != nil {
		return 0, false
	}
	return float64(t.Unix()), true
}

type fileRec struct {
	Ino     uint64               `json:"ino"`
	Offset  int64                `json:"offset"`
	Buckets map[string][]float64 `json:"buckets"`
	Models  map[string]float64   `json:"models"`
	Unknown []string             `json:"unknown"`
	Entries int64                `json:"entries"`
	Dupes   int64                `json:"dupes"`
	Carry   [][2]any             `json:"carry"`
}

type usageCache struct {
	Version int                 `json:"version"`
	Updated float64             `json:"updated"`
	Files   map[string]*fileRec `json:"files"`
}

type transcriptLine struct {
	Message   json.RawMessage `json:"message"`
	RequestID any             `json:"requestId"`
	Timestamp any             `json:"timestamp"`
}

type transcriptMessage struct {
	ID    any            `json:"id"`
	Model any            `json:"model"`
	Usage map[string]any `json:"usage"`
}

var usageNeedle = []byte(`"usage"`)

// scanFile reads new complete lines from one transcript into time slots. Only
// whole lines are consumed so a session being appended to right now resumes
// exactly where we stopped; carry re-seeds the dedupe window from the last pass.
func scanFile(path string, rec *fileRec, start int64) {
	var seen []string
	seenSet := map[string]bool{}
	remember := func(key string) {
		if len(seen) == dedupeWindow {
			delete(seenSet, seen[0])
			seen = seen[1:]
		}
		seen = append(seen, key)
		seenSet[key] = true
	}
	carryKeys := map[string][2]any{}
	dedupeKey := func(id, req any) string {
		raw, _ := json.Marshal([2]any{id, req})
		carryKeys[string(raw)] = [2]any{id, req}
		return string(raw)
	}
	for _, item := range rec.Carry {
		remember(dedupeKey(item[0], item[1]))
	}

	offset := start
	unknown := map[string]bool{}
	for _, m := range rec.Unknown {
		unknown[m] = true
	}
	ok := hud.EachLine(path, start, func(raw []byte) bool {
		if raw[len(raw)-1] != '\n' {
			return false // partial trailing line: leave it for the next pass
		}
		offset += int64(len(raw))
		if !hud.ContainsAny(raw, usageNeedle) {
			return true
		}
		var line transcriptLine
		if json.Unmarshal(raw, &line) != nil || len(line.Message) == 0 {
			return true
		}
		var msg transcriptMessage
		if json.Unmarshal(line.Message, &msg) != nil || msg.Usage == nil {
			return true
		}
		if msg.ID != nil || line.RequestID != nil {
			key := dedupeKey(msg.ID, line.RequestID)
			if seenSet[key] {
				rec.Dupes++
				return true
			}
			remember(key)
		}
		when, ok := parseISOUTC(line.Timestamp)
		if !ok {
			return true
		}
		model := hud.Str(msg.Model)
		if model == "" || model == "<synthetic>" {
			return true
		}
		usd, tokens, known := estimateEntryUSD(msg.Usage, model, when)
		if usd <= 0 && tokens <= 0 {
			return true
		}
		if !known {
			unknown[model] = true
		}
		key := slotKey(when)
		slot := rec.Buckets[key]
		if len(slot) < 3 {
			slot = []float64{0, 0, 0}
		}
		slot[0] += usd
		slot[1] += float64(tokens)
		slot[2]++
		rec.Buckets[key] = slot
		rec.Models[model] += usd
		rec.Entries++
		return true
	})
	if !ok {
		return
	}
	rec.Offset = offset
	rec.Unknown = rec.Unknown[:0]
	for m := range unknown {
		rec.Unknown = append(rec.Unknown, m)
	}
	sort.Strings(rec.Unknown)
	if len(seen) > dedupeCarry {
		seen = seen[len(seen)-dedupeCarry:]
	}
	rec.Carry = rec.Carry[:0]
	for _, k := range seen {
		rec.Carry = append(rec.Carry, carryKeys[k])
	}
}

func usageCachePath(home string) string {
	return filepath.Join(home, "cache", "claude-usage.json")
}

func loadUsageCache(home string) usageCache {
	raw, err := os.ReadFile(usageCachePath(home))
	if err != nil {
		return usageCache{}
	}
	var c usageCache
	if json.Unmarshal(raw, &c) != nil || c.Version != cacheVersion {
		return usageCache{}
	}
	return c
}

type totals struct {
	buckets   map[string][]float64
	models    map[string]float64
	unknown   []string
	entries   int64
	dupes     int64
	files     int
	rescanned int
}

func sumTotals(files map[string]*fileRec, rescanned int) totals {
	t := totals{buckets: map[string][]float64{}, models: map[string]float64{}, unknown: []string{},
		files: len(files), rescanned: rescanned}
	unknown := map[string]bool{}
	for _, rec := range files {
		if rec == nil {
			continue
		}
		for k, vals := range rec.Buckets {
			slot := t.buckets[k]
			if slot == nil {
				slot = []float64{0, 0, 0}
				t.buckets[k] = slot
			}
			for i := 0; i < 3 && i < len(vals); i++ {
				slot[i] += vals[i]
			}
		}
		for m, usd := range rec.Models {
			t.models[m] += usd
		}
		for _, m := range rec.Unknown {
			unknown[m] = true
		}
		t.entries += rec.Entries
		t.dupes += rec.Dupes
	}
	for m := range unknown {
		t.unknown = append(t.unknown, m)
	}
	sort.Strings(t.unknown)
	return t
}

// collectUsage keeps the per-file slot ledger for a profile. ttl < 0 means the
// default; 0 forces a filesystem pass.
func collectUsage(home string, refresh bool, ttl float64) totals {
	if ttl < 0 {
		ttl = periodTTL()
	}
	var cache usageCache
	if !refresh {
		cache = loadUsageCache(home)
	}
	if !refresh && len(cache.Files) > 0 && cache.Updated != 0 {
		if age := hud.Now() - cache.Updated; age >= 0 && age < ttl {
			return sumTotals(cache.Files, 0)
		}
	}

	var found []string
	_ = filepath.WalkDir(filepath.Join(home, "projects"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".jsonl") {
			found = append(found, p)
		}
		return nil
	})
	sort.Strings(found)

	fresh := make(map[string]*fileRec, len(found))
	rescanned := 0
	for _, p := range found {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		ino := fileIno(fi)
		prev := cache.Files[p]
		prevOK := prev != nil && prev.Ino == ino && prev.Offset <= fi.Size()
		if prevOK && prev.Offset == fi.Size() {
			fresh[p] = prev
			continue
		}
		rec := prev
		start := int64(0)
		if prevOK {
			start = prev.Offset
		} else {
			rec = &fileRec{}
		}
		rec.Ino = ino
		if rec.Buckets == nil {
			rec.Buckets = map[string][]float64{}
		}
		if rec.Models == nil {
			rec.Models = map[string]float64{}
		}
		rec.Offset = start
		scanFile(p, rec, start)
		rescanned++
		fresh[p] = rec
	}

	blob, err := json.Marshal(usageCache{Version: cacheVersion, Updated: hud.Now(), Files: fresh})
	if err == nil {
		_ = hud.AtomicWrite(usageCachePath(home), blob)
	}
	return sumTotals(fresh, rescanned)
}

// sumWindow sums the slots that begin inside [start, end). Boundary slots are
// attributed whole, to exactly one window, so nothing is double-counted.
func sumWindow(buckets map[string][]float64, start, end float64) (usd float64, tokens, turns int64) {
	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		hs, ok := slotStart(k)
		if !ok || hs < start || hs >= end {
			continue
		}
		vals := buckets[k]
		usd += vals[0]
		tokens += int64(vals[1])
		if len(vals) > 2 {
			turns += int64(vals[2])
		}
	}
	return usd, tokens, turns
}

// ---------------------------------------------------------------------------
// Report
// ---------------------------------------------------------------------------

// Report fields are declared alphabetically: --json has always sorted its keys.
type report struct {
	Auth                 string             `json:"auth"`
	Billing              string             `json:"billing"`
	GeneratedAt          float64            `json:"generatedAt"`
	Home                 string             `json:"home"`
	LiveUsageError       string             `json:"liveUsageError,omitempty"`
	ModelCostUSD         map[string]float64 `json:"modelCostUsd"`
	MonthlyCostUSD       float64            `json:"monthlyCostUsd"`
	MonthlyTokens        int64              `json:"monthlyTokens"`
	MonthlyTurns         int64              `json:"monthlyTurns"`
	Scanned              scanStats          `json:"scanned"`
	Source               string             `json:"source"`
	UnknownModels        []string           `json:"unknownModels"`
	UtilizationAgeS      *float64           `json:"utilizationAgeS"`
	UtilizationSource    string             `json:"utilizationSource"`
	WeeklyCostUSD        float64            `json:"weeklyCostUsd"`
	WeeklyTokens         int64              `json:"weeklyTokens"`
	WeeklyTurns          int64              `json:"weeklyTurns"`
	WeeklyUtilizationPct *float64           `json:"weeklyUtilizationPct"`
	Window               reportWindow       `json:"window"`
}

type scanStats struct {
	DuplicatesSkipped int64 `json:"duplicatesSkipped"`
	Entries           int64 `json:"entries"`
	Files             int   `json:"files"`
	Rescanned         int   `json:"rescanned"`
}

type reportWindow struct {
	MonthEnd      float64 `json:"monthEnd"`
	MonthStart    float64 `json:"monthStart"`
	WeekAnchorSrc string  `json:"weekAnchorSource"`
	WeekEnd       float64 `json:"weekEnd"`
	WeekSource    string  `json:"weekSource"`
	WeekStart     float64 `json:"weekStart"`
}

type reportOpts struct {
	refresh    bool
	now        float64
	live       map[string]any
	limits     *rateLimits // the statusline payload's block, fresh
	projectDir string
	ttl        float64
}

func buildReport(home string, o reportOpts) report {
	now := o.now
	// A key-billed home has no quota window: never let a stray credentials file,
	// payload or cache turn its "wk" into a subscription week.
	billing := authMode(home, o.projectDir)
	subscription := billing == "subscription"
	oauth := subscription && profileHasOAuth(home)
	var resetAt, weeklyPct, pctAge *float64
	anchor, pctSource := "none", "none"

	if subscription && o.live != nil && o.live["error"] == nil {
		bucket := hud.Obj(o.live["seven_day"])
		if t, ok := parseISOUTC(bucket["resets_at"]); ok {
			resetAt = &t
		}
		if util, ok := hud.Num(bucket["utilization"]); ok {
			weeklyPct = &util
		}
		anchor, pctSource = "api", "api"
		zero := 0.0
		pctAge = &zero
	}

	// A seven_day window only exists on a subscription, so seeing one settles
	// the auth mode even where credentials live outside .credentials.json.
	if subscription && resetAt == nil {
		source := "statusline"
		limits := rateLimits{}
		if o.limits != nil {
			limits = *o.limits
		}
		if limits.SevenDay == nil {
			source = "rate_limits_cache"
			limits = loadRateLimits(home, now)
		}
		if week := limits.SevenDay; week != nil {
			oauth = true
			r := week.ResetsAt
			resetAt = &r
			anchor = source
			if weeklyPct == nil {
				p := week.UsedPercentage
				weeklyPct = &p
				pctSource = source
				age := 0.0
				if source == "rate_limits_cache" && limits.SavedAt != 0 {
					age = now - limits.SavedAt
				}
				pctAge = &age
			}
		}
	}

	wStart, wEnd, wSource := weekBounds(now, resetAt, oauth)
	mStart, mEnd := monthBounds(now)
	data := collectUsage(home, o.refresh, o.ttl)
	wUSD, wTok, wTurns := sumWindow(data.buckets, wStart, wEnd)
	mUSD, mTok, mTurns := sumWindow(data.buckets, mStart, mEnd)

	auth := "api_key_or_gateway"
	if oauth || billing == "enterprise" {
		auth = "oauth"
	}
	return report{
		Auth: auth, Billing: billing, GeneratedAt: now, Home: home,
		ModelCostUSD: data.models, MonthlyCostUSD: mUSD, MonthlyTokens: mTok, MonthlyTurns: mTurns,
		Scanned:           scanStats{data.dupes, data.entries, data.files, data.rescanned},
		Source:            "local_transcripts_api_price_estimate",
		UnknownModels:     data.unknown,
		UtilizationAgeS:   pctAge,
		UtilizationSource: pctSource,
		WeeklyCostUSD:     wUSD, WeeklyTokens: wTok, WeeklyTurns: wTurns,
		WeeklyUtilizationPct: weeklyPct,
		Window: reportWindow{MonthEnd: mEnd, MonthStart: mStart, WeekAnchorSrc: anchor,
			WeekEnd: wEnd, WeekSource: wSource, WeekStart: wStart},
	}
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

func usageUSD(usd float64, approx bool) string {
	if usd <= 0 {
		return "$0.00"
	}
	var s string
	switch {
	case usd >= 100:
		s = fmt.Sprintf("$%.0f", usd)
	case usd >= 10:
		s = fmt.Sprintf("$%.1f", usd)
	case usd >= 0.01:
		s = fmt.Sprintf("$%.2f", usd)
	default:
		s = fmt.Sprintf("$%.3f", usd)
	}
	if approx {
		return "~" + s
	}
	return s
}

func usageTokens(n int64) string {
	f := float64(n)
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.1fB", f/1_000_000_000)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", f/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", f/1_000)
	}
	return strconv.FormatInt(n, 10)
}

func renderUsage(r report, win string, color, approx bool) string {
	var bits []string
	if (win == "week" || win == "both") && r.WeeklyCostUSD > 0 {
		bits = append(bits, hud.Paint(usageUSD(r.WeeklyCostUSD, approx)+" wk", hud.Magenta, color))
	}
	if (win == "month" || win == "both") && r.MonthlyCostUSD > 0 {
		bits = append(bits, hud.Paint(usageUSD(r.MonthlyCostUSD, approx)+" mo", hud.Magenta, color))
	}
	return strings.Join(bits, hud.Paint(" · ", hud.Dim, color))
}

func renderValidation(r report) string {
	ts := func(v float64) string { return hud.Epoch(v).Local().Format("2006-01-02 15:04 MST") }
	win := r.Window
	oauth := r.Auth == "oauth"
	var l []string
	add := func(format string, args ...any) { l = append(l, fmt.Sprintf(format, args...)) }
	add("profile          %s", r.Home)
	add("auth             %s", r.Auth)
	add("")
	if oauth {
		add("seven_day window")
	} else {
		add("weekly window")
	}
	add("  bounds         %s  →  %s", ts(win.WeekStart), ts(win.WeekEnd))
	add("  anchor         %s (from %s)", win.WeekSource, win.WeekAnchorSrc)

	switch {
	case r.WeeklyUtilizationPct != nil:
		ageS := ""
		if r.UtilizationAgeS != nil && *r.UtilizationAgeS > 1 {
			ageS = fmt.Sprintf(", %ds old", int(*r.UtilizationAgeS))
		}
		add("  API says       %.0f%% used  [%s%s]", *r.WeeklyUtilizationPct, r.UtilizationSource, ageS)
	case oauth:
		add("  API says       (unavailable)")
	default:
		add("  API says       n/a — no quota window on this auth mode")
	}
	add("  local est      %s  %s tok  %d turns", usageUSD(r.WeeklyCostUSD, true), usageTokens(r.WeeklyTokens), r.WeeklyTurns)
	if r.WeeklyUtilizationPct != nil && *r.WeeklyUtilizationPct > 0 && r.WeeklyCostUSD > 0 {
		implied := r.WeeklyCostUSD / (*r.WeeklyUtilizationPct / 100.0)
		add("  implied 100%%   %s  (what a full week's quota is worth at API rates)", usageUSD(implied, true))
	}
	add("")
	add("calendar month")
	add("  bounds         %s  →  %s", ts(win.MonthStart), ts(win.MonthEnd))
	add("  local est      %s  %s tok  %d turns", usageUSD(r.MonthlyCostUSD, true), usageTokens(r.MonthlyTokens), r.MonthlyTurns)

	if len(r.ModelCostUSD) > 0 {
		add("")
		add("all-time by model (retained transcripts only)")
		models := make([]string, 0, len(r.ModelCostUSD))
		for m := range r.ModelCostUSD {
			models = append(models, m)
		}
		sort.SliceStable(models, func(i, j int) bool {
			a, b := r.ModelCostUSD[models[i]], r.ModelCostUSD[models[j]]
			if a != b {
				return a > b
			}
			return models[i] < models[j]
		})
		for _, m := range models {
			add("  %-24s %s", m, usageUSD(r.ModelCostUSD[m], true))
		}
	}
	add("")
	add("scanned          %d transcripts (%d re-read), %d usage blocks, %d duplicates skipped",
		r.Scanned.Files, r.Scanned.Rescanned, r.Scanned.Entries, r.Scanned.DuplicatesSkipped)
	if len(r.UnknownModels) > 0 {
		add("unknown models   %s (priced at the %.2f/%.2f default)",
			strings.Join(r.UnknownModels, ", "), defaultPriceIn, defaultPriceOut)
	}
	add("")
	if oauth {
		add("Dollars are API-rate estimates, not billed amounts — a subscription charges none of this.")
	} else {
		add("This auth mode IS billed per token, so these track a real bill — but they are still price-table estimates, not an invoice.")
	}
	add("They only cover transcripts still on disk; Claude Code prunes projects/ after cleanupPeriodDays (30 by default).")
	return strings.Join(l, "\n")
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// Usage is `agent-statusline -claude-usage`: estimated weekly/monthly $ for a
// profile from its local transcripts, priced at public API rates.
func Usage(args []string) int {
	fs := flag.NewFlagSet("agent-statusline -claude-usage", flag.ContinueOnError)
	homeFlag := fs.String("home", "", "Profile home (default: transcript_path, $CLAUDE_CONFIG_DIR, ~/.claude)")
	asJSON := fs.Bool("json", false, "Machine-readable report")
	validate := fs.Bool("validate", false, "Compare the local weekly estimate against the live seven_day %")
	win := fs.String("window", "both", "week, month or both")
	noApprox := fs.Bool("no-approx", false, "Drop the leading ~")
	refresh := fs.Bool("refresh", false, "Ignore the incremental cache")
	color := fs.Bool("color", false, "Emit ANSI color")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch *win {
	case "week", "month", "both":
	default:
		fmt.Fprintf(os.Stderr, "invalid -window %q\n", *win)
		return 2
	}

	payload := map[string]any{}
	if !hud.IsTTY(0) {
		if raw, err := io.ReadAll(os.Stdin); err == nil {
			payload = hud.ParseObject(raw)
		}
	}
	home := resolveHome(payload)
	if *homeFlag != "" {
		home = hud.ExpandUser(*homeFlag)
	}
	ws := hud.Obj(payload["workspace"])
	projectDir := hud.Str(hud.Or(ws["project_dir"], ws["current_dir"], payload["cwd"]))

	var live map[string]any
	if *validate && authMode(home, projectDir) == "subscription" {
		live = fetchLiveUsage(home)
	}
	// --validate and --json are inspection paths: never answer from a stale TTL.
	ttl := -1.0
	if *validate || *asJSON {
		ttl = 0
	}
	limits := sanitizeRateLimits(payload["rate_limits"])
	r := buildReport(home, reportOpts{refresh: *refresh, now: hud.Now(), live: live,
		limits: &limits, projectDir: projectDir, ttl: ttl})
	if live != nil {
		if e := hud.Str(live["error"]); e != "" {
			r.LiveUsageError = e
		}
	}
	switch {
	case *asJSON:
		writeJSON(os.Stdout, r)
	case *validate:
		// Only meaningful for OAuth: other modes have no quota window to query,
		// so a missing credentials file there is expected, not a failure.
		if r.LiveUsageError != "" && r.Auth == "oauth" {
			fmt.Fprintf(os.Stderr, "note: live usage API unavailable (%s) — falling back to the statusline's rate-limits cache\n\n", r.LiveUsageError)
		}
		fmt.Println(renderValidation(r))
	default:
		if out := renderUsage(r, *win, *color, !*noApprox); out != "" {
			fmt.Println(out)
		}
	}
	return 0
}
