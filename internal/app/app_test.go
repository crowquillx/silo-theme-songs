package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/pluginapp"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

// Every server here is local, so the pauses between requests are shortened.
func TestMain(m *testing.M) {
	ratelimit.ExternalInterval = 0
	ratelimit.FailureDelay = time.Millisecond
	os.Exit(m.Run())
}

// fakeDB is ThemerrDB with a theme for the movies 1 to 600 in themes.
type fakeDB struct {
	*httptest.Server
	mu      sync.Mutex
	themes  map[int]string
	index   string // answers the index requests instead of themes when set
	status  int    // answers every request when set
	drop    bool   // closes every connection without an answer
	items   int
	indexes int
}

func newFakeDB(t *testing.T) *fakeDB {
	d := &fakeDB{themes: map[int]string{}}
	for id := 1; id <= 600; id++ {
		d.themes[id] = link(id)
	}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		index := r.URL.Path == "/assets/search/movies.json"
		if index {
			d.indexes++
		} else {
			d.items++
		}
		var id int
		switch {
		case d.drop:
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
		case d.status != 0:
			w.WriteHeader(d.status)
		case index && d.index != "":
			io.WriteString(w, d.index)
		case index:
			io.WriteString(w, indexOf(d.themes))
		default:
			fmt.Sscanf(r.URL.Path, "/movies/themoviedb/%d.json", &id)
			if d.themes[id] == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, `{"youtube_theme_url":%q}`, d.themes[id])
		}
	}))
	// The HTTP client repeats a request by itself when a reused connection
	// drops, so use each only once to keep the counts exact.
	d.Config.SetKeepAlivesEnabled(false)
	t.Cleanup(d.Close)
	return d
}

func link(id int) string { return fmt.Sprintf("https://www.youtube.com/watch?v=%011d", id) }

func indexOf(themes map[int]string) string {
	rows := []map[string]any{}
	for id := range themes {
		rows = append(rows, map[string]any{"id": id, "title": "T"})
	}
	data, _ := json.Marshal(rows)
	return string(data)
}

// set changes the fake and returns the requests counted since the last call.
func (d *fakeDB) set(change func()) (items, indexes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	items, indexes = d.items, d.indexes
	d.items, d.indexes = 0, 0
	if change != nil {
		change()
	}
	return
}

func (d *fakeDB) expect(t *testing.T, items, indexes int) {
	t.Helper()
	if i, x := d.set(nil); i != items || x != indexes {
		t.Fatalf("requests: %d items, %d indexes; want %d and %d", i, x, items, indexes)
	}
}

func movie(id int) pluginapp.Target {
	return pluginapp.Target{Item: siloapi.Item{ID: fmt.Sprint("m", id), Type: "movie", Title: "Movie", TMDB: fmt.Sprint(id)}}
}

// run looks up movies like one run of a new plugin process does. It returns
// the link or the error code of each.
func run(t *testing.T, d *fakeDB, cfg pluginapp.Config, full bool, ids ...int) map[int]string {
	t.Helper()
	a := start(t, d, cfg)
	a.BeginRun(full)
	out := map[int]string{}
	for _, id := range ids {
		c, err := a.Select(context.Background(), movie(id))
		if err != nil {
			out[id] = strings.TrimPrefix(err.Error(), "provider themerrdb: ")
		} else {
			out[id] = c[0].URL
		}
	}
	if err := a.EndRun(true); err != nil {
		t.Fatal(err)
	}
	return out
}

func start(t *testing.T, d *fakeDB, cfg pluginapp.Config) *App {
	t.Helper()
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a := p.(*App)
	a.resolver.DB.BaseURL, a.resolver.DB.ProbeDelay = d.URL, time.Millisecond
	return a
}

func config(t *testing.T) pluginapp.Config { return pluginapp.Config{StateDir: t.TempDir()} }

func span(from, to int) (ids []int) {
	for id := from; id <= to; id++ {
		ids = append(ids, id)
	}
	return
}

func statePath(cfg pluginapp.Config) string { return filepath.Join(cfg.StateDir, "themerrdb.json") }

// elapse makes the saved answers older.
func elapse(t *testing.T, cfg pluginapp.Config, by time.Duration) {
	t.Helper()
	data, err := os.ReadFile(statePath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Version int                       `json:"version"`
		Indexes map[string]map[string]any `json:"indexes"`
		URLs    map[string]map[string]any `json:"urls"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	for _, m := range []map[string]map[string]any{state.Indexes, state.URLs} {
		for _, v := range m {
			for _, key := range []string{"fetched", "refused", "checked"} {
				if n, ok := v[key].(float64); ok && n > 0 {
					v[key] = int64(n - by.Seconds())
				}
			}
		}
	}
	data, _ = json.Marshal(state)
	if err := os.WriteFile(statePath(cfg), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// Of 100 movies, 50 have a theme. The first run reads the index after 40
// lookups. The next day's run needs only the index and a seventh of the links.
func TestDailyRunAsksOnlyForWhatMayHaveChanged(t *testing.T) {
	d, cfg := newFakeDB(t), config(t)
	ids := append(span(551, 600), span(601, 650)...)
	first := run(t, d, cfg, true, ids...)
	if first[551] != link(551) || first[601] != "absent" || first[650] != "absent" {
		t.Fatalf("answers: %v", first)
	}
	d.expect(t, 50, 1)
	info, err := os.Stat(statePath(cfg))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("saved state: %v %v", info, err)
	}

	// Again on the same day.
	run(t, d, cfg, true, ids...)
	d.expect(t, 0, 0)

	elapse(t, cfg, 24*time.Hour)
	next := run(t, d, cfg, true, ids...)
	items, indexes := d.set(nil)
	if items < 7 || items > 8 || indexes != 1 {
		t.Fatalf("next day: %d items, %d indexes", items, indexes)
	}
	for id, want := range first {
		if next[id] != want {
			t.Fatalf("movie %d: %q, then %q", id, want, next[id])
		}
	}

	// Every link is asked for again within a week.
	elapse(t, cfg, 7*24*time.Hour)
	run(t, d, cfg, true, ids...)
	d.expect(t, 50, 1)
}

func TestFewLookupsDoNotReadTheIndex(t *testing.T) {
	d, cfg := newFakeDB(t), config(t)
	ids := span(581, 620)
	run(t, d, cfg, true, ids[:39]...)
	d.expect(t, 39, 0)
	// The absent ones are asked for every day, as nothing else tells.
	run(t, d, cfg, true, ids[:39]...)
	d.expect(t, 19, 0)
}

func TestUnusableIndexFallsBackToLookups(t *testing.T) {
	ids := span(1, 60)
	missing := map[int]string{}
	for id := 1; id <= 499; id++ {
		missing[id] = link(id)
	}
	for name, body := range map[string]string{
		"not JSON":      "<html>",
		"not a list":    `{"id":1}`,
		"empty":         "[]",
		"short":         indexOf(missing),
		"without IDs":   "[" + strings.Repeat(`{"title":"T"},`, 700) + `{"title":"T"}]`,
		"cut off":       indexOf(newFakeDB(t).themes)[:5000],
		"IDs as string": strings.ReplaceAll(indexOf(newFakeDB(t).themes), `"id":`, `"id":"x`),
	} {
		t.Run(name, func(t *testing.T) {
			d, cfg := newFakeDB(t), config(t)
			d.set(func() { d.index = body })
			got := run(t, d, cfg, true, ids...)
			if len(got) != 60 || got[60] != link(60) {
				t.Fatalf("answers: %v", got)
			}
			d.expect(t, 60, 1)
			// It is not read again that day.
			run(t, d, cfg, true, span(601, 645)...)
			d.expect(t, 45, 0)
		})
	}
}

func TestShrunkIndexIsRefusedForAWeek(t *testing.T) {
	d, cfg := newFakeDB(t), config(t)
	d.set(func() {
		for id := 1001; id <= 1400; id++ {
			d.themes[id] = link(id)
		}
	})
	absent := span(601, 660)
	run(t, d, cfg, true, absent...)
	d.expect(t, 40, 1)
	d.set(func() {
		small := map[int]string{}
		for id := 1; id <= 600; id++ {
			small[id] = link(id)
		}
		d.index = indexOf(small)
	})
	elapse(t, cfg, 24*time.Hour)
	if got := run(t, d, cfg, true, 1400); got[1400] != link(1400) {
		t.Fatalf("a theme missing from the shrunk index: %v", got)
	}
	d.expect(t, 1, 1)
	// A run with one lookup is no reason to read the index the next day.
	elapse(t, cfg, 24*time.Hour)
	run(t, d, cfg, true, absent...)
	d.expect(t, 60, 1)
	elapse(t, cfg, 6*24*time.Hour)
	run(t, d, cfg, true, absent...)
	d.expect(t, 0, 1)
}

// An index that lost a theme in use does not hide it: the ID is looked up.
func TestSavedLinkMissingFromIndexIsLookedUp(t *testing.T) {
	d, cfg := newFakeDB(t), config(t)
	run(t, d, cfg, true, 1, 2)
	elapse(t, cfg, 8*24*time.Hour)
	d.set(func() {
		without := map[int]string{}
		for id := 3; id <= 600; id++ {
			without[id] = link(id)
		}
		d.index = indexOf(without)
		delete(d.themes, 2)
	})
	got := run(t, d, cfg, true, append(span(601, 645), 1, 2)...)
	if got[1] != link(1) || got[2] != "absent" {
		t.Fatalf("answers: %q %q", got[1], got[2])
	}
	if items, indexes := d.set(nil); indexes != 1 || items != 42 {
		t.Fatalf("requests: %d %d", items, indexes)
	}
}

func TestChangedLinkIsFoundDailyWithRedownload(t *testing.T) {
	on := true
	for _, redownload := range []bool{false, true} {
		d, cfg := newFakeDB(t), config(t)
		if redownload {
			cfg.Redownload = &on
		}
		ids := span(1, 7)
		run(t, d, cfg, true, ids...)
		d.set(func() {
			for _, id := range ids {
				d.themes[id] = link(id + 1000)
			}
		})
		elapse(t, cfg, 24*time.Hour)
		changed := 0
		for id, got := range run(t, d, cfg, true, ids...) {
			if got == link(id+1000) {
				changed++
			}
		}
		if want := map[bool]int{false: 1, true: 7}[redownload]; changed != want {
			t.Fatalf("redownload %v: %d changed links found, want %d", redownload, changed, want)
		}
	}
}

func TestOutageStopsLookupsAndUsesSavedLinks(t *testing.T) {
	for name, fail := range map[string]func(*fakeDB){
		"dropped connections": func(d *fakeDB) { d.drop = true },
		"HTTP 503":            func(d *fakeDB) { d.status = http.StatusServiceUnavailable },
	} {
		t.Run(name, func(t *testing.T) {
			d, cfg := newFakeDB(t), config(t)
			ids := append(span(551, 600), span(601, 650)...)
			run(t, d, cfg, true, ids...)
			elapse(t, cfg, 24*time.Hour)
			d.set(func() { fail(d) })
			got := run(t, d, cfg, true, append(ids, 1)...)
			// Two lookups with their retries, whatever the library's size.
			items, indexes := d.set(nil)
			if indexes+items > 6 {
				t.Fatalf("requests during the outage: %d items, %d indexes", items, indexes)
			}
			// Movie 1 is new. The day-old index still tells what has no theme.
			if got[551] != link(551) || got[600] != link(600) || got[650] != "absent" || got[1] != "transient" {
				t.Fatalf("answers: %v", got)
			}
			d.set(func() { d.drop, d.status = false, 0 })
			if got := run(t, d, cfg, true, 1); got[1] != link(1) {
				t.Fatalf("after the outage: %v", got)
			}
		})
	}
}

// One failure is not an outage: the next lookup waits, asks and carries on.
func TestShortInterruptionDoesNotStopLookups(t *testing.T) {
	d, cfg := newFakeDB(t), config(t)
	a := start(t, d, cfg)
	a.BeginRun(true)
	d.set(func() { d.drop = true })
	if _, err := a.Select(context.Background(), movie(1)); !provider.IsCode(err, provider.Transient) {
		t.Fatalf("dropped: %v", err)
	}
	d.set(func() { d.drop = false })
	for id := 2; id <= 4; id++ {
		if _, err := a.Select(context.Background(), movie(id)); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.Status()) != 0 {
		t.Fatal("one failure stopped the lookups")
	}
	// A cancelled run does not wait for the probe.
	d.set(func() { d.drop = true })
	a.resolver.DB.ProbeDelay = time.Hour
	a.Select(context.Background(), movie(5))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := a.Select(ctx, movie(6)); err != context.DeadlineExceeded {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestDamagedStateIsIgnoredAndReplaced(t *testing.T) {
	for name, text := range map[string]string{
		"not JSON":      "{",
		"other version": `{"version":2,"urls":{"movie/1":{"url":"` + link(9) + `","checked":99999999999}}}`,
		"bad link":      fmt.Sprintf(`{"version":1,"urls":{"movie/1":{"url":"https://evil.example/a.mp3","checked":%d}}}`, time.Now().Unix()),
		"bad index":     fmt.Sprintf(`{"version":1,"indexes":{"movie":{"fetched":%d,"ids":[3,2]},"tv":null}}`, time.Now().Unix()),
		"future":        `{"version":1,"urls":{"movie/1":{"url":"` + link(9) + `","checked":99999999999}}}`,
		"too large":     strings.Repeat(" ", 9<<20),
	} {
		t.Run(name, func(t *testing.T) {
			d, cfg := newFakeDB(t), config(t)
			if err := os.WriteFile(statePath(cfg), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			if got := run(t, d, cfg, true, 1); got[1] != link(1) {
				t.Fatalf("answer: %v", got)
			}
			d.expect(t, 1, 0)
			run(t, d, cfg, true, 1)
			d.expect(t, 0, 0)
		})
	}
}

func TestOverridesAndTemplatesBypassSavedLinks(t *testing.T) {
	d, cfg := newFakeDB(t), config(t)
	run(t, d, cfg, true, 1, 2)
	d.set(nil)
	cfg.Provider = json.RawMessage(`{"url_overrides":{"m1":"` + link(77) + `"}}`)
	if got := run(t, d, cfg, true, 1, 2); got[1] != link(77) || got[2] != link(2) {
		t.Fatalf("override: %v", got)
	}
	if a := start(t, d, cfg); a.UsesLookup(movie(1)) || !a.UsesLookup(movie(2)) {
		t.Fatal("wrong lookup need with an override")
	}
	cfg.Provider = json.RawMessage(`{"direct_template":"https://audio.example.org/{tmdbId}.mp3","allowed_audio_hosts":["audio.example.org"]}`)
	if got := run(t, d, cfg, true, 1); got[1] != "https://audio.example.org/1.mp3" {
		t.Fatalf("template: %v", got)
	}
	d.expect(t, 0, 0)
}

func TestRefreshLooksADeadLinkUpAgain(t *testing.T) {
	d, cfg := newFakeDB(t), config(t)
	run(t, d, cfg, true, 1, 2)
	d.set(func() { d.themes[1] = link(1001) })
	refresh := func(id int) (string, bool) {
		a := start(t, d, cfg)
		a.BeginRun(true)
		c, err := a.Select(context.Background(), movie(id))
		if err != nil {
			t.Fatal(err)
		}
		fresh, ok := a.Refresh(context.Background(), movie(id), c[0])
		if err := a.EndRun(true); err != nil {
			t.Fatal(err)
		}
		return fresh.URL, ok
	}
	// The link was looked up just now, so asking again would tell nothing.
	if _, ok := refresh(1); ok {
		t.Fatal("refreshed a new link")
	}
	d.expect(t, 0, 0)
	elapse(t, cfg, 21*time.Hour)
	if url, ok := refresh(1); !ok || url != link(1001) {
		t.Fatalf("refresh: %q %v", url, ok)
	}
	if _, ok := refresh(2); ok {
		t.Fatal("the same link counted as another one")
	}
	d.expect(t, 2, 0)
}
