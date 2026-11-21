package grok

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/swarupsengupta2007/configs/platform/statusline/internal/hud"
)

func billingServer(t *testing.T, handler http.HandlerFunc) *int {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	oldCredits, oldMonthly := creditsURL, monthlyURL
	creditsURL, monthlyURL = srv.URL+"/credits", srv.URL+"/monthly"
	t.Cleanup(func() { creditsURL, monthlyURL = oldCredits, oldMonthly })
	return &hits
}

func grokHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	auth := `{"https://auth.x.ai::id":{"key":"token-long-enough"}}`
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(auth), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestBillingFailureBacksOff(t *testing.T) {
	home := grokHome(t)
	hits := billingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	now := hud.Now()
	if got := getCreditUsage(home, now); got != nil {
		t.Fatalf("usage from a 401: %v", got)
	}
	if *hits != 2 {
		t.Fatalf("first lookup: %d requests, want 2", *hits)
	}
	if got := getCreditUsage(home, now+1); got != nil || *hits != 2 {
		t.Fatalf("inside the backoff: usage %v, %d requests, want none and 2", got, *hits)
	}
	when := hud.Epoch(now - billingTTLMS/1000 - 1)
	if err := os.Chtimes(billingFailMarker(home), when, when); err != nil {
		t.Fatal(err)
	}
	getCreditUsage(home, now)
	if *hits != 4 {
		t.Fatalf("after the backoff: %d requests, want 4", *hits)
	}
}

func TestBillingSuccessClearsBackoff(t *testing.T) {
	home := grokHome(t)
	billingServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"config":{"creditUsagePercent":12,"currentPeriod":{"type":"WEEK","end":"2030-01-01T00:00:00Z"}}}`))
	})
	markBillingFailed(home)
	when := hud.Epoch(hud.Now() - 3600)
	if err := os.Chtimes(billingFailMarker(home), when, when); err != nil {
		t.Fatal(err)
	}
	got := getCreditUsage(home, hud.Now())
	if pct, _ := hud.Num(got["percent"]); pct != 12 {
		t.Fatalf("usage: %v", got)
	}
	if _, err := os.Stat(billingFailMarker(home)); !os.IsNotExist(err) {
		t.Fatalf("marker survived a success: %v", err)
	}
}

func TestNoAllowanceIsCached(t *testing.T) {
	home := grokHome(t)
	hits := billingServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"config":{"monthlyLimit":0,"currentPeriod":{"type":"WEEK","start":"2020-01-01T00:00:00Z","end":"2030-01-01T00:00:00Z"}}}`))
	})
	now := hud.Now()
	if got := getCreditUsage(home, now); got["metric"] != "no_allowance" || got["source"] != "live" {
		t.Fatalf("first lookup: %v", got)
	}
	if got := getCreditUsage(home, now+1); got["metric"] != "no_allowance" || got["source"] != "cache" {
		t.Fatalf("second lookup: %v", got)
	}
	if *hits != 2 {
		t.Fatalf("%d requests, want 2", *hits)
	}
}

func TestSessionSpendReadsAppendsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "updates.jsonl")
	turn := func(ticks string) string {
		return `{"params":{"update":{"sessionUpdate":"turn_completed","usage":{"totalTokens":10,"costUsdTicks":` + ticks + `}}}}`
	}
	write := func(flag int, text string) {
		t.Helper()
		f, err := os.OpenFile(path, flag, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			t.Fatal(err)
		}
		// The size check is what notices an append; keep mtime out of it.
		_ = os.Chtimes(path, time.Unix(1000, 0), time.Unix(1000, 0))
	}
	check := func(when string, turns, tokens int64) {
		t.Helper()
		got := readSessionSpend(path)
		if got.turnsWithUsage != turns || got.totalTokens != tokens {
			t.Fatalf("%s: %d turns, %d tokens; want %d, %d", when, got.turnsWithUsage, got.totalTokens, turns, tokens)
		}
	}
	const create, appendTo = os.O_CREATE | os.O_WRONLY | os.O_TRUNC, os.O_APPEND | os.O_WRONLY

	write(create, turn("1")+"\n"+turn("2")+"\n")
	check("first scan", 2, 20)
	check("unchanged", 2, 20)
	// The original's readline-after-seek lost the line straight after the offset.
	write(appendTo, turn("3")+"\n")
	check("one appended line", 3, 30)
	half := turn("4")
	write(appendTo, half[:20])
	check("half a line", 3, 30)
	write(appendTo, half[20:]+"\n")
	check("rest of the line", 4, 40)
	write(create, turn("5")+"\n")
	check("truncated file", 1, 10)
}
