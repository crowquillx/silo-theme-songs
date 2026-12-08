package anime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/internal/mapping"
	"github.com/crowquillx/silo-theme-songs/pkg/pluginapp"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

// TVDB 1000 season 1 holds AniDB 200 then 100; AniDB 700 is on TVDB 4000
// season 1 only.
const animapFixture = `{"version":2,"generated_at":"2026-12-01T09:00:00Z","sources":{"mapping":{"revision":"r1"},"anidb":{"titles_dump":"2026-12-01"}},"attribution":{"license":"ODbL-1.0","contents_license":"DbCL-1.0","notice":"test"},"anime":[
{"anidb_id":100,"type":"TV","tvdb_id":1000,"last":{"regular":12},"episodes":[{"kind":"regular","start":1,"end":12,"tvdb":[{"season":1,"episode":13}]}]},
{"anidb_id":200,"type":"TV","tvdb_id":1000,"last":{"regular":12},"episodes":[{"kind":"regular","start":1,"end":12,"tvdb":[{"season":1,"episode":1}]}]},
{"anidb_id":700,"type":"TV","tvdb_id":4000,"last":{"regular":12},"episodes":[{"kind":"regular","start":1,"end":12,"tvdb":[{"season":1,"episode":1}]}]}
],"entries":[]}`

const fallbackFixture = `{"$meta":{"schema_version":"3"},"tvdb_show:1000:s1":{"anidb:999:R":{"1-24":"1-24"}},"tmdb_show:77:s1":{"anidb:100:R":{"1-12":"1-12"}},"tvdb_show:4000:s2":{"anidb:700:R":{"1-12":"1-12"}},"tmdb_show:88:s2":{"anidb:700:R":{"1-12":"1-12"}},"tvdb_show:5000:s1":{"anidb:800:R":{"1-12":"1-12"}}}`

func writeState(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func animapMeta(t *testing.T, checked time.Time, url string) string {
	sum := sha256.Sum256([]byte(animapFixture))
	b, err := json.Marshal(mapping.AnimapMeta{URL: url, Tag: "v2026.12.01", SHA256: hex.EncodeToString(sum[:]), CheckedAt: checked})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func season(tvdb, tmdb string, n int) pluginapp.Target {
	return pluginapp.Target{Item: siloapi.Item{ID: "show", Type: "series", TVDB: tvdb, TMDB: tmdb}, Season: &siloapi.Season{Number: n}}
}

func ids(r mapping.Result) string {
	out := []string{}
	for _, m := range r.Matches {
		out = append(out, m.AniDBID)
	}
	return strings.Join(out, ",")
}

func TestAnimapComesFirstAndManualMappingsWin(t *testing.T) {
	dir := t.TempDir()
	writeState(t, dir, map[string]string{"animap.json": animapFixture, "animap-meta.json": animapMeta(t, time.Now(), mapping.DefaultAnimapURL), "anibridge-v3.json": fallbackFixture})
	cfg, _ := json.Marshal(ProviderConfig{ManualMappings: map[string][]string{"tvdb_show:1000:s2": {"42"}}})
	p, err := New(pluginapp.Config{StateDir: dir, FFprobe: "ffprobe", AnimeProvider: cfg})
	if err != nil {
		t.Fatal(err)
	}
	a := p.(*Adapter)
	a.lastRefresh = time.Now()
	for _, tc := range []struct {
		target      pluginapp.Target
		status      mapping.Status
		source, ids string
	}{
		// animap's TVDB answer beats AniBridge's TVDB and TMDB answers.
		{season("1000", "77", 1), mapping.Resolved, "animap", "200,100"},
		{season("1000", "", 2), mapping.Resolved, "manual", "42"},
		// animap places nothing on season 2, so AniBridge answers even
		// though animap puts 700 on season 1.
		{season("4000", "88", 2), mapping.Resolved, "anibridge", "700"},
		{season("5000", "", 1), mapping.Resolved, "anibridge", "800"},
		{season("", "77", 1), mapping.Resolved, "anibridge", "100"},
	} {
		got, err := a.resolve(tc.target)
		if err != nil || got.Status != tc.status || got.Provenance.Name != tc.source || ids(got) != tc.ids {
			t.Errorf("TVDB %s TMDB %s s%d = %s %q %q %v; want %s %q %q", tc.target.Item.TVDB, tc.target.Item.TMDB, tc.target.Season.Number, got.Status, got.Provenance.Name, ids(got), err, tc.status, tc.source, tc.ids)
		}
	}
	if claimed, err := a.Claims(context.Background(), []pluginapp.Target{{Item: siloapi.Item{ID: "x", Type: "series", TVDB: "4000", TMDB: "88"}}, season("4000", "88", 2)}); err != nil || !claimed {
		t.Fatalf("a fallback-mapped series was not claimed: %v %v", claimed, err)
	}
	status := strings.Join(a.Status(), "\n")
	if !strings.Contains(status, "animap v2026.12.01, built 2026-12-01") || strings.Contains(status, "failed") {
		t.Fatalf("status: %s", status)
	}
}

func TestMissingOrBrokenAnimapFallsBackToAniBridge(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"missing": {"anibridge-v3.json": fallbackFixture},
		"broken":  {"anibridge-v3.json": fallbackFixture, "animap.json": `{"version":2,`},
	} {
		dir := t.TempDir()
		writeState(t, dir, files)
		p, err := New(pluginapp.Config{StateDir: dir, FFprobe: "ffprobe"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		a := p.(*Adapter)
		got, err := a.resolve(season("1000", "", 1))
		if err != nil || got.Provenance.Name != "anibridge" || ids(got) != "999" {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
		status := strings.Join(a.Status(), "\n")
		if (name == "broken") != strings.Contains(status, "animap unavailable (saved animap copy unreadable") {
			t.Fatalf("%s status: %q", name, status)
		}
	}
}

func TestAnimapRefreshesOncePerIntervalAcrossRestarts(t *testing.T) {
	var calls atomic.Int32
	sum := sha256.Sum256([]byte(animapFixture))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/animap.json":
			if r.Header.Get("If-None-Match") == `"e1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"e1"`)
			w.Write([]byte(animapFixture))
		case "/animap.json.sha256":
			w.Write([]byte(hex.EncodeToString(sum[:]) + "  animap.json\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	cfg, _ := json.Marshal(ProviderConfig{AnimapURL: srv.URL + "/animap.json"})
	open := func() *Adapter {
		p, err := New(pluginapp.Config{StateDir: dir, FFprobe: "ffprobe", AnimeProvider: cfg})
		if err != nil {
			t.Fatal(err)
		}
		a := p.(*Adapter)
		a.mapping.HTTP = srv.Client()
		return a
	}
	a := open()
	if err := a.refreshAnimap(context.Background(), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := saveAnimapMeta(dir, a.animap); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || a.mapping.Animap() == nil {
		t.Fatalf("first refresh: calls=%d", calls.Load())
	}
	// A restart within the interval loads the saved copy and asks nothing.
	b := open()
	if err := b.refreshAnimap(context.Background(), 24*time.Hour); err != nil || calls.Load() != 2 || b.mapping.Animap() == nil {
		t.Fatalf("restart refreshed early: calls=%d err=%v", calls.Load(), err)
	}
	// After the interval, a conditional request finds the copy current.
	b.animap.CheckedAt = time.Now().Add(-25 * time.Hour)
	if err := b.refreshAnimap(context.Background(), 24*time.Hour); err != nil || calls.Load() != 3 || time.Since(b.animap.CheckedAt) > time.Minute {
		t.Fatalf("due refresh: calls=%d err=%v meta=%+v", calls.Load(), err, b.animap)
	}
	// A failed check keeps the copy and reports the error.
	b.config.AnimapURL = srv.URL + "/gone.json"
	if err := b.refreshAnimap(context.Background(), 24*time.Hour); err == nil || b.mapping.Animap() == nil {
		t.Fatalf("failed check: %v", err)
	}
	if status := strings.Join(b.Status(), "\n"); !strings.Contains(status, "animap update failed") || !strings.Contains(status, "still using animap built 2026-12-01") {
		t.Fatalf("status after failure: %q", status)
	}
}
