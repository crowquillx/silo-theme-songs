package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestThemerrDBCooldownSurvivesNewClient(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	first := &ThemerrDB{BaseURL: srv.URL, Client: srv.Client()}
	if _, err := first.Lookup(context.Background(), Movie, "10"); err == nil {
		t.Fatal("first lookup accepted HTTP 429")
	}
	second := &ThemerrDB{BaseURL: srv.URL, Client: srv.Client()}
	started := time.Now()
	if _, err := second.Lookup(context.Background(), Movie, "11"); err == nil || !strings.Contains(err.Error(), "transient") {
		t.Fatalf("second lookup: %v", err)
	}
	if calls.Load() != 1 || time.Since(started) > time.Second {
		t.Fatalf("new client sent request during cooldown: calls=%d elapsed=%s", calls.Load(), time.Since(started))
	}
}

// A pause ThemerrDB asks for is kept without counting as further failures, and
// lookups go on once it is over.
func TestSavedLookupsKeepRetryAfter(t *testing.T) {
	var calls atomic.Int32
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer limited.Close()
	db := &ThemerrDB{BaseURL: limited.URL, StateDir: t.TempDir()}
	db.BeginRun(true, false)
	for _, id := range []string{"1", "2", "3", "4", "5"} {
		if _, err := db.Lookup(context.Background(), Movie, id); !IsCode(err, Transient) {
			t.Fatalf("lookup %s: %v", id, err)
		}
	}
	wait := time.Until(db.saved.probeAt)
	if calls.Load() != 1 || db.saved.failures != 1 || wait < 590*time.Second || wait > 600*time.Second || !db.Missed() {
		t.Fatalf("requests=%d failures=%d next in %s", calls.Load(), db.saved.failures, wait)
	}
	// The pause belongs to the server, so another one stands in for its end.
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"youtube_theme_url":"https://youtu.be/abcdefghijk"}`))
	}))
	defer healthy.Close()
	db.BaseURL, db.saved.probeAt = healthy.URL, time.Now()
	if _, err := db.Lookup(context.Background(), Movie, "6"); err != nil || db.saved.failures != 0 {
		t.Fatalf("after the pause: %v", err)
	}
}

func TestDefaultThemerrDBHost(t *testing.T) {
	if defaultDBURL != "https://themerr.lizardbyte.dev/ThemerrDB" {
		t.Fatalf("default ThemerrDB endpoint = %s", defaultDBURL)
	}
}

// A small library's items are asked for one by one. "No theme" is remembered
// for a while, but not for someone who has just added one.
func TestFreshRunAsksAgainAboutMissingThemes(t *testing.T) {
	var calls atomic.Int32
	var added atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if !added.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(`{"youtube_theme_url":"https://youtu.be/abcdefghijk"}`))
	}))
	defer srv.Close()
	db := &ThemerrDB{BaseURL: srv.URL, StateDir: t.TempDir()}
	lookup := func(fresh bool) error {
		db.BeginRun(true, fresh)
		_, err := db.Lookup(context.Background(), Movie, "1")
		return err
	}
	if err := lookup(true); !IsCode(err, Absent) {
		t.Fatal(err)
	}
	added.Store(true)
	if err := lookup(true); !IsCode(err, Absent) || calls.Load() != 1 {
		t.Fatalf("asked again at once: %v, %d requests", err, calls.Load())
	}
	entry := db.cache["movie/1"]
	entry.asked = entry.asked.Add(-10 * time.Minute)
	db.cache["movie/1"] = entry
	if err := lookup(false); !IsCode(err, Absent) || calls.Load() != 1 {
		t.Fatalf("a scheduled run asked again: %v, %d requests", err, calls.Load())
	}
	if err := lookup(true); err != nil || calls.Load() != 2 {
		t.Fatalf("theme just added: %v, %d requests", err, calls.Load())
	}
}
