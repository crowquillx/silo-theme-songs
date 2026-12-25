package anime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/internal/mapping"
	"github.com/crowquillx/silo-theme-songs/pkg/pluginapp"
	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

const listsFixture = `<anime-list><anime anidbid="700" tvdbid="4000" defaulttvdbseason="3"/></anime-list>`

// mappingHost serves the three mapping files and records each request as
// "<path> <status>".
type mappingHost struct {
	*httptest.Server
	files map[string]string
	drop  bool // break every connection halfway through the body
	mu    sync.Mutex
	log   []string
}

// TestMain shortens the pauses between requests: every server here is a local
// stand-in. Package ratelimit tests the pacing itself.
func TestMain(m *testing.M) {
	ratelimit.ExternalInterval = time.Millisecond
	ratelimit.FailureDelay = 10 * time.Millisecond
	os.Exit(m.Run())
}

func newMappingHost(t *testing.T) *mappingHost {
	h := &mappingHost{files: map[string]string{"/animap.json": animapFixture, "/anibridge.json": fallbackFixture, "/lists.xml": listsFixture}}
	h.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		data, ok := h.files[strings.TrimSuffix(r.URL.Path, ".sha256")]
		if !ok {
			h.log = append(h.log, r.URL.Path+" 404")
			http.NotFound(w, r)
			return
		}
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			w.Write([]byte(sum))
			return
		}
		if h.drop {
			h.log = append(h.log, r.URL.Path+" dropped")
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Write([]byte(data[:len(data)/2]))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		if r.Header.Get("If-None-Match") == `"`+sum+`"` {
			h.log = append(h.log, r.URL.Path+" 304")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		h.log = append(h.log, r.URL.Path+" 200")
		w.Header().Set("ETag", `"`+sum+`"`)
		w.Write([]byte(data))
	}))
	t.Cleanup(h.Close)
	return h
}

// start opens the provider as a new plugin process does.
func (h *mappingHost) start(t *testing.T, dir string) *Adapter {
	t.Helper()
	cfg, _ := json.Marshal(ProviderConfig{AnimapURL: h.URL + "/animap.json", AniBridgeURL: h.URL + "/anibridge.json", AnimeListsURL: h.URL + "/lists.xml"})
	p, err := New(pluginapp.Config{StateDir: dir, FFprobe: "ffprobe", AnimeProvider: cfg})
	if err != nil {
		t.Fatal(err)
	}
	a := p.(*Adapter)
	a.mapping.HTTP = h.Client()
	return a
}

// requests returns what was asked since the last call.
func (h *mappingHost) requests() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := strings.Join(h.log, ", ")
	h.log = nil
	return out
}

// expire makes every saved check time older than the update interval.
func expire(t *testing.T, dir string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "*-meta.json"))
	for _, f := range files {
		var m mapping.Meta
		raw, _ := os.ReadFile(f)
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		m.CheckedAt = m.CheckedAt.Add(-25 * time.Hour)
		raw, _ = json.Marshal(m)
		if err := os.WriteFile(f, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// answers checks one season only each source knows.
func answers(t *testing.T, a *Adapter, animap, anibridge, lists string) {
	t.Helper()
	for _, tc := range []struct {
		tvdb   string
		season int
		want   string
	}{{"1000", 1, animap}, {"5000", 1, anibridge}, {"4000", 3, lists}} {
		got, err := a.resolve(season(tc.tvdb, "", tc.season))
		if err != nil || ids(got) != tc.want {
			t.Errorf("TVDB %s season %d = %q %v, want %q", tc.tvdb, tc.season, ids(got), err, tc.want)
		}
	}
}

const all200 = "/animap.json 200, /anibridge.json 200, /lists.xml 200"
const all304 = "/animap.json 304, /anibridge.json 304, /lists.xml 304"

func refreshed(t *testing.T, h *mappingHost, dir, want string) *Adapter {
	t.Helper()
	a := h.start(t, dir)
	if got := h.requests(); got != "" || a.mapping.HasSnapshots() {
		t.Fatal("opening the provider read the mapping data")
	}
	if err := a.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.requests(); got != want {
		t.Fatalf("requests: %s; want %s", got, want)
	}
	return a
}

func TestMappingsAreCheckedOncePerIntervalAcrossRestarts(t *testing.T) {
	h, dir := newMappingHost(t), t.TempDir()
	a := refreshed(t, h, dir, all200)
	answers(t, a, "200,100", "800", "700")
	// A restart within the interval asks nothing.
	b := refreshed(t, h, dir, "")
	answers(t, b, "200,100", "800", "700")
	// The process checks again when the saved check is due, not a full
	// interval after its own start.
	if !b.lastRefresh.Equal(a.sources[0].meta.CheckedAt) {
		t.Fatalf("next check counts from %s, not %s", b.lastRefresh, a.sources[0].meta.CheckedAt)
	}
	// After it, unchanged files are not sent again.
	expire(t, dir)
	answers(t, refreshed(t, h, dir, all304), "200,100", "800", "700")
	refreshed(t, h, dir, "")
	// Only the changed file is.
	h.files["/anibridge.json"] = strings.Replace(fallbackFixture, "anidb:800:R", "anidb:801:R", 1)
	expire(t, dir)
	answers(t, refreshed(t, h, dir, "/animap.json 304, /anibridge.json 200, /lists.xml 304"), "200,100", "801", "700")
	answers(t, refreshed(t, h, dir, ""), "200,100", "801", "700")
}

func TestFailedMappingUpdatesKeepTheLastGoodCopy(t *testing.T) {
	h, dir := newMappingHost(t), t.TempDir()
	refreshed(t, h, dir, all200)
	good := h.files
	const dropped = "/animap.json dropped, /anibridge.json dropped, /lists.xml dropped"
	for name, tc := range map[string]struct {
		files map[string]string
		drop  bool
		want  string
	}{
		"not found":          {files: map[string]string{}, want: "/animap.json 404, /anibridge.json 404, /lists.xml 404"},
		"unreadable":         {files: map[string]string{"/animap.json": "{", "/anibridge.json": "{", "/lists.xml": "<"}, want: all200},
		"dropped connection": {files: map[string]string{"/animap.json": animapFixture + " ", "/anibridge.json": fallbackFixture + " ", "/lists.xml": listsFixture + " "}, drop: true, want: dropped},
	} {
		t.Run(name, func(t *testing.T) {
			h.files, h.drop = tc.files, tc.drop
			expire(t, dir)
			a := refreshed(t, h, dir, tc.want)
			answers(t, a, "200,100", "800", "700")
			status := strings.Join(a.Status(), "\n")
			for _, s := range []string{"animap update failed", "still using animap built 2026-12-01", "anibridge update failed", "anime-lists update failed"} {
				if !strings.Contains(status, s) {
					t.Errorf("status lacks %q: %s", s, status)
				}
			}
			// The failed check is due again, and the copy is still whole.
			h.files, h.drop = good, false
			a = refreshed(t, h, dir, all304)
			answers(t, a, "200,100", "800", "700")
			if status := strings.Join(a.Status(), "\n"); strings.Contains(status, "failed") {
				t.Errorf("status after recovery: %s", status)
			}
		})
	}
}

func TestOfflineStartUsesSavedMappings(t *testing.T) {
	h, dir := newMappingHost(t), t.TempDir()
	refreshed(t, h, dir, all200)
	expire(t, dir)
	h.Close()
	answers(t, refreshed(t, h, dir, ""), "200,100", "800", "700")
	// With no saved copy there is nothing to answer with.
	if err := h.start(t, t.TempDir()).refresh(context.Background()); err == nil {
		t.Fatal("refresh without any mapping data succeeded")
	}
}

func TestDamagedMappingCopyIsDownloadedAgain(t *testing.T) {
	h, dir := newMappingHost(t), t.TempDir()
	refreshed(t, h, dir, all200)
	file, metaFile := filepath.Join(dir, "anibridge-v3.json"), filepath.Join(dir, "anibridge-meta.json")
	restore := func() { writeState(t, dir, map[string]string{"anibridge-v3.json": fallbackFixture}) }

	// Its hash no longer matches its state, so its ETag is not sent.
	writeState(t, dir, map[string]string{"anibridge-v3.json": fallbackFixture[:100]})
	answers(t, refreshed(t, h, dir, "/anibridge.json 200"), "200,100", "800", "700")
	if raw, _ := os.ReadFile(file); string(raw) != fallbackFixture {
		t.Fatal("the damaged copy was not replaced")
	}

	// The same offline: the other sources still answer.
	writeState(t, dir, map[string]string{"anibridge-v3.json": fallbackFixture[:100]})
	delete(h.files, "/anibridge.json")
	a := refreshed(t, h, dir, "/anibridge.json 404")
	answers(t, a, "200,100", "", "700")
	if status := strings.Join(a.Status(), "\n"); !strings.Contains(status, "anibridge unavailable") {
		t.Fatalf("status: %s", status)
	}
	h.files["/anibridge.json"] = fallbackFixture

	// A copy whose state is current but which this version cannot parse, as
	// after an upgrade, is not kept because the server says it is current.
	bad := `{"$meta":{"schema_version":"2"}}`
	meta, _ := json.Marshal(mapping.Meta{URL: h.URL + "/anibridge.json", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(bad))), CheckedAt: time.Now()})
	writeState(t, dir, map[string]string{"anibridge-v3.json": bad, "anibridge-meta.json": string(meta)})
	answers(t, refreshed(t, h, dir, "/anibridge.json 200"), "200,100", "800", "700")

	// A missing or unreadable state only costs one download.
	for _, state := range []string{"", "{"} {
		restore()
		if err := os.WriteFile(metaFile, []byte(state), 0600); err != nil {
			t.Fatal(err)
		}
		answers(t, refreshed(t, h, dir, "/anibridge.json 200"), "200,100", "800", "700")
	}
	if err := os.Remove(metaFile); err != nil {
		t.Fatal(err)
	}
	answers(t, refreshed(t, h, dir, "/anibridge.json 200"), "200,100", "800", "700")
}

// A copy or state that could not be saved, as on a full disk, stays in use and
// is saved by the next refresh without another download.
func TestFailedSavesAreRetried(t *testing.T) {
	for _, name := range []string{"animap.json", "anibridge-v3.json", "anime-lists.xml", "animap-meta.json", "anibridge-meta.json", "anime-lists-meta.json"} {
		t.Run(name, func(t *testing.T) {
			h, dir := newMappingHost(t), t.TempDir()
			a := h.start(t, dir)
			// A folder in the file's place makes only its rename fail.
			block := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Join(block, "x"), 0700); err != nil {
				t.Fatal(err)
			}
			for i, want := range []string{all200, ""} {
				err := a.refresh(context.Background())
				if name == "animap.json" {
					// The run goes on with the copy in memory.
					if status := strings.Join(a.Status(), "\n"); err != nil || !strings.Contains(status, "animap update failed") {
						t.Fatalf("refresh %d: %v; status %s", i, err, status)
					}
					a.lastRefresh = time.Time{}
				} else if err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("refresh %d with an unwritable file: %v", i, err)
				}
				if got := h.requests(); got != want {
					t.Fatalf("refresh %d requests: %s; want %s", i, got, want)
				}
			}
			answers(t, a, "200,100", "800", "700")
			if err := os.RemoveAll(block); err != nil {
				t.Fatal(err)
			}
			if err := a.refresh(context.Background()); err != nil || h.requests() != "" {
				t.Fatalf("refresh once writable: %v", err)
			}
			// An offline restart has every copy and knows it is current.
			h.Close()
			b := refreshed(t, h, dir, "")
			answers(t, b, "200,100", "800", "700")
			if status := strings.Join(b.Status(), "\n"); strings.Contains(status, "failed") || strings.Contains(status, "unavailable") {
				t.Errorf("status: %s", status)
			}
		})
	}
}

func TestClockSetBackDoesNotStopChecks(t *testing.T) {
	h, dir := newMappingHost(t), t.TempDir()
	a := refreshed(t, h, dir, all200)
	// As after a restart, when the time comes from disk, and the clock was
	// then set back by 30 days.
	a.lastRefresh = time.Now().Add(30 * 24 * time.Hour).Round(0)
	for _, s := range a.sources {
		s.meta.CheckedAt = a.lastRefresh
	}
	if err := a.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.requests(); got != all304 {
		t.Fatalf("requests: %s; want %s", got, all304)
	}
}

// Bytes that were not checked are never used: a copy that changes while its
// source is asked about it is downloaded again.
func TestCopyChangedDuringCheckIsNotUsed(t *testing.T) {
	h, dir := newMappingHost(t), t.TempDir()
	refreshed(t, h, dir, all200)
	expire(t, dir)
	a := h.start(t, dir)
	s, update := a.sources[1], a.sources[1].update
	s.update = func(ctx context.Context, url string, held mapping.Meta) (mapping.Meta, []byte, error) {
		if held.SHA256 != "" {
			writeState(t, dir, map[string]string{s.file: strings.Replace(fallbackFixture, "anidb:800:R", "anidb:801:R", 1)})
		}
		return update(ctx, url, held)
	}
	if err := a.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.requests(); got != "/animap.json 304, /anibridge.json 304, /anibridge.json 200, /lists.xml 304" {
		t.Fatalf("requests: %s", got)
	}
	answers(t, a, "200,100", "800", "700")
}

// A run cancelled during a check does not count as one: the next run of the
// same process asks again, and the page shows no failure.
func TestCancelledCheckIsRepeated(t *testing.T) {
	h, dir := newMappingHost(t), t.TempDir()
	refreshed(t, h, dir, "/animap.json 200, /anibridge.json 200, /lists.xml 200")
	expire(t, dir)
	a := h.start(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.refresh(ctx); err != context.Canceled {
		t.Fatalf("cancelled check: %v", err)
	}
	if status := strings.Join(a.Status(), " "); strings.Contains(status, "failed") || strings.Contains(status, "unavailable") {
		t.Fatalf("status: %s", status)
	}
	h.requests()
	if err := a.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.requests(); got != "/animap.json 304, /anibridge.json 304, /lists.xml 304" {
		t.Fatalf("next run asked: %s", got)
	}
}
