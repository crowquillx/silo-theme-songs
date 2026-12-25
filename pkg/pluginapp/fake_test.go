package pluginapp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// fakeSilo serves the parts of Silo's API the plugin uses, for one library
// of movies or series folders beneath root.
type fakeSilo struct {
	*httptest.Server
	t       *testing.T
	root    string
	libType string

	mu sync.Mutex
	// items are listed in the catalog in order, or the last one first when
	// asked for the last added.
	items []*fakeItem
	// owners maps theme owner IDs (items and seasons) to their folders.
	owners map[string]string
	// visible lists owners whose themes Silo has scanned.
	visible map[string]bool
	scans   []string
	// scanStatus answers POST /scan; 0 means 202.
	scanStatus int
	// scanDiscovers makes a scan request list the theme at once.
	scanDiscovers bool
	apiCalls      atomic.Int32
	// served, if set, runs after each request with the lock held.
	served func(path string)
	// profile is the primary profile GET /profiles lists.
	profile map[string]any
	// listings are the catalog pages asked for, as "sort cursor".
	listings []string
	// drop breaks the connection of a request it returns true for.
	drop func(path string) bool
	// refuseNewest and inexact stand for a Silo without the added_at sort or
	// an exact total.
	refuseNewest, inexact bool
	// failed is a path that answers HTTP 500; a final * stands for any rest.
	failed string
	// failStatus is what failed paths answer instead of HTTP 500.
	failStatus int
	// broken holds the status that reads of single items answer.
	broken map[string]int
	// accountQuality is the playback quality limit of the key's account.
	accountQuality string
	// noListing withdraws the administrator catalog listing.
	noListing bool
	// pageSize is the rows in a listing page; 0 means all.
	pageSize int
	// lastPage, if set, is the listing page after which Silo wrongly says
	// that there are no more.
	lastPage int
	// beforePage, if set, runs with the lock held before each listing page,
	// counted from 0, and may answer it with an HTTP error status.
	beforePage func(page int) int
}

type fakeItem struct {
	id, kind, title, tvdb string
	dir                   string
	videos                []fakeVideo
	// hidden leaves the title out of what the profile sees.
	hidden bool
	// unlisted leaves the item out of the administrator listing.
	unlisted bool
}

type fakeVideo struct {
	id, path        string
	season, episode int
	// last is the last episode in a multi-episode file.
	last int
	// library is the file's library when it is not "lib".
	library string
	// missing marks a file row Silo keeps for a file it no longer finds, or
	// one it did not match to an episode.
	missing bool
	// root is the file's observed root when it is not the item's folder.
	root string
}

func (v fakeVideo) lib() string {
	if v.library != "" {
		return v.library
	}
	return "lib"
}

// listingRows returns the administrator listing of the library in content ID
// order, as listAdminCatalogItems does: hidden titles included, missing files
// left out, and a multi-episode file under its first episode.
func (f *fakeSilo) listingRows() []map[string]any {
	version := func(v fakeVideo) any {
		return map[string]any{"file_id": v.id, "library_id": v.lib(), "file_path": v.path}
	}
	rows := []map[string]any{}
	for _, item := range f.items {
		if item.unlisted {
			continue
		}
		own := []any{}
		episodes := map[string][]any{}
		for _, v := range item.videos {
			if v.missing {
				continue
			}
			if item.kind == "movie" {
				own = append(own, version(v))
				continue
			}
			id := fmt.Sprintf("%s:s%de%d", item.id, v.season, v.episode)
			if episodes[id] == nil {
				rows = append(rows, map[string]any{"content_id": id, "type": "episode", "title": "Episode", "series_id": item.id, "season_number": v.season, "episode_number": v.episode})
			}
			episodes[id] = append(episodes[id], version(v))
		}
		for _, row := range rows {
			if v := episodes[row["content_id"].(string)]; v != nil {
				row["versions"] = v
			}
		}
		rows = append(rows, map[string]any{"content_id": item.id, "type": item.kind, "title": item.title, "versions": own})
	}
	slices.SortFunc(rows, func(a, b map[string]any) int {
		return strings.Compare(a["content_id"].(string), b["content_id"].(string))
	})
	return rows
}

// serveListing answers one page. Its cursor is the last content ID, so a page
// reads the catalog as it is then.
func (f *fakeSilo) serveListing(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("include_file_paths") != "true" || q.Get("library_id") != "lib" || q.Get("limit") != "200" {
		f.t.Errorf("listing query %v", q)
	}
	page := 0
	after, number, _ := strings.Cut(q.Get("cursor"), "|")
	fmt.Sscan(number, &page)
	if f.beforePage != nil {
		if status := f.beforePage(page); status != 0 {
			w.WriteHeader(status)
			return
		}
	}
	rows := f.listingRows()
	rows = slices.DeleteFunc(rows, func(row map[string]any) bool { return row["content_id"].(string) <= after })
	info := map[string]any{"has_more": false}
	if f.pageSize > 0 && len(rows) > f.pageSize {
		rows = rows[:f.pageSize]
		if f.lastPage > 0 && page+1 >= f.lastPage {
			json.NewEncoder(w).Encode(map[string]any{"items": rows, "page": info})
			return
		}
		info = map[string]any{"has_more": true, "next_cursor": fmt.Sprintf("%s|%d", rows[len(rows)-1]["content_id"], page+1)}
	}
	json.NewEncoder(w).Encode(map[string]any{"items": rows, "page": info})
}

func newFakeSilo(t *testing.T, libType string) *fakeSilo {
	t.Helper()
	f := &fakeSilo{t: t, root: t.TempDir(), libType: libType, owners: map[string]string{}, visible: map[string]bool{}, scanDiscovers: true}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

// addMovie creates root/<title>/movie.mkv.
func (f *fakeSilo) addMovie(id, title string) *fakeItem {
	f.t.Helper()
	dir := filepath.Join(f.root, title)
	video := filepath.Join(dir, "movie.mkv")
	if err := os.MkdirAll(dir, 0755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(video, []byte("video"), 0644); err != nil {
		f.t.Fatal(err)
	}
	item := &fakeItem{id: id, kind: "movie", title: title, dir: dir, videos: []fakeVideo{{id: id + "-file", path: video, season: -1}}}
	f.mu.Lock()
	f.items = append(f.items, item)
	f.owners[id] = dir
	f.mu.Unlock()
	return item
}

// addSeries creates root/<title>/Season 01/e1.mkv.
func (f *fakeSilo) addSeries(id, title, tvdb string) *fakeItem {
	f.t.Helper()
	dir := filepath.Join(f.root, title)
	season := filepath.Join(dir, "Season 01")
	video := filepath.Join(season, "e1.mkv")
	if err := os.MkdirAll(season, 0755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(video, []byte("video"), 0644); err != nil {
		f.t.Fatal(err)
	}
	item := &fakeItem{id: id, kind: "series", title: title, tvdb: tvdb, dir: dir, videos: []fakeVideo{{id: id + "-e1", path: video, season: 1, episode: 1}}}
	f.mu.Lock()
	f.items = append(f.items, item)
	f.owners[id] = dir
	f.owners[id+":s1"] = season
	f.mu.Unlock()
	return item
}

// addSeason adds root/<title>/Season NN/e1.mkv to a series.
func (f *fakeSilo) addSeason(item *fakeItem, season int) string {
	f.t.Helper()
	dir := filepath.Join(item.dir, fmt.Sprintf("Season %02d", season))
	video := filepath.Join(dir, "e1.mkv")
	if err := os.MkdirAll(dir, 0755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(video, []byte("video"), 0644); err != nil {
		f.t.Fatal(err)
	}
	f.mu.Lock()
	item.videos = append(item.videos, fakeVideo{id: fmt.Sprintf("%s-s%de1", item.id, season), path: video, season: season, episode: 1})
	f.owners[fmt.Sprintf("%s:s%d", item.id, season)] = dir
	f.mu.Unlock()
	return dir
}

func (f *fakeSilo) scanned() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.scans...)
}

func (f *fakeSilo) item(id string) *fakeItem {
	for _, item := range f.items {
		if item.id == id {
			return item
		}
	}
	return nil
}

// remove takes an item out of the catalog, but leaves its files.
func (f *fakeSilo) remove(id string) {
	f.items = slices.DeleteFunc(f.items, func(v *fakeItem) bool { return v.id == id })
	delete(f.owners, id)
}

// gone reports whether path is about an item Silo does not have.
func (f *fakeSilo) gone(path string) bool {
	for _, prefix := range []string{"/catalog/items/", "/catalog/series/", "/admin/items/"} {
		if rest, ok := strings.CutPrefix(path, prefix); ok {
			id, _, _ := strings.Cut(rest, "/")
			return f.item(id) == nil && f.owners[id] == ""
		}
	}
	return false
}

func (f *fakeSilo) serve(w http.ResponseWriter, r *http.Request) {
	f.apiCalls.Add(1)
	// Profiles are listed for the account, without a profile.
	profile := "primary"
	if r.URL.Path == "/api/v2/profiles" {
		profile = ""
	}
	if r.Header.Get("Authorization") != "Bearer fixture-secret" || r.Header.Get("X-Profile-Id") != profile {
		f.t.Errorf("wrong credentials for %s", r.URL.Path)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/api/v2")
	send := func(v any) { json.NewEncoder(w).Encode(v) }
	if f.served != nil {
		defer f.served(path)
	}
	if f.drop != nil && f.drop(path) {
		panic(http.ErrAbortHandler)
	}
	switch {
	case f.failed != "" && (path == f.failed || strings.HasSuffix(f.failed, "*") && strings.HasPrefix(path, strings.TrimSuffix(f.failed, "*"))):
		if f.failStatus == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "3600")
		}
		w.WriteHeader(cmp.Or(f.failStatus, http.StatusInternalServerError))
	case f.broken[strings.TrimPrefix(path, "/catalog/items/")] != 0:
		w.WriteHeader(f.broken[strings.TrimPrefix(path, "/catalog/items/")])
	case f.gone(path):
		http.NotFound(w, r)
	case path == "/account/me":
		send(map[string]any{"id": "7", "role": "admin"})
	case path == "/admin/users/7":
		send(map[string]any{"id": "7", "max_playback_quality": nil, "effective_policy": map[string]any{"max_playback_quality": f.accountQuality}})
	case r.Method == http.MethodGet && path == "/profiles":
		p := map[string]any{"id": "primary", "name": "Main", "is_primary": true, "excluded_tags": []string{}}
		for k, v := range f.profile {
			p[k] = v
		}
		send(map[string]any{"items": []any{p}})
	case r.Method == http.MethodPost && path == "/scan":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		f.scans = append(f.scans, body["path"])
		if f.scanStatus != 0 {
			w.WriteHeader(f.scanStatus)
			return
		}
		if f.scanDiscovers {
			owner := filepath.Dir(filepath.Dir(body["path"]))
			for id, dir := range f.owners {
				if dir == owner {
					f.visible[id] = true
				}
			}
		}
		w.WriteHeader(http.StatusAccepted)
		send(map[string]string{"status": "accepted", "mode": "file", "library_id": body["library_id"]})
	case path == "/admin/catalog/capabilities":
		if f.noListing {
			http.NotFound(w, r)
			return
		}
		send(map[string]any{"state": "available", "item_file_paths": true})
	case path == "/admin/catalog/items":
		f.serveListing(w, r)
	case path == "/catalog/themes/capabilities":
		send(map[string]string{"state": "available"})
	case path == "/libraries":
		send(map[string]any{"items": []any{
			map[string]any{"id": "lib", "name": "Library", "type": f.libType, "enabled": true, "paths": []string{f.root}},
			map[string]any{"id": "music", "name": "Music", "type": "music", "enabled": true, "paths": []string{"/music"}},
		}})
	case path == "/catalog":
		f.catalog(w, r.URL.Query())
	case strings.HasPrefix(path, "/catalog/items/") && strings.HasSuffix(path, "/versions"):
		item := f.item(strings.TrimSuffix(strings.TrimPrefix(path, "/catalog/items/"), "/versions"))
		versions := []any{}
		for _, v := range item.videos {
			if !v.missing {
				versions = append(versions, map[string]string{"file_id": v.id})
			}
		}
		send(map[string]any{"items": versions})
	case strings.HasPrefix(path, "/catalog/items/"):
		id := strings.TrimPrefix(path, "/catalog/items/")
		v := map[string]any{"content_id": id}
		if item := f.item(id); item != nil {
			v["type"], v["title"], v["tvdb_id"] = item.kind, item.title, item.tvdb
		}
		if f.visible[id] {
			titles := []any{}
			entries, _ := os.ReadDir(filepath.Join(f.owners[id], "theme-music"))
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".mp3") {
					titles = append(titles, map[string]string{"id": e.Name(), "title": strings.TrimSuffix(e.Name(), ".mp3")})
				}
			}
			v["themes"] = map[string]any{"owner_id": id, "items": titles}
		}
		send(v)
	case strings.HasPrefix(path, "/admin/items/") && strings.HasSuffix(path, "/files"):
		item := f.item(strings.TrimSuffix(strings.TrimPrefix(path, "/admin/items/"), "/files"))
		files := []any{}
		for _, v := range item.videos {
			root := item.dir
			if v.root != "" {
				root = v.root
			}
			files = append(files, map[string]string{"id": v.id, "library_id": v.lib(), "file_path": v.path, "observed_root_path": root})
		}
		send(map[string]any{"items": files, "page": map[string]any{"has_more": false}})
	case strings.HasPrefix(path, "/catalog/series/") && strings.HasSuffix(path, "/seasons"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/catalog/series/"), "/seasons")
		numbers := []int{}
		for _, v := range f.item(id).videos {
			if !v.missing && !slices.Contains(numbers, v.season) {
				numbers = append(numbers, v.season)
			}
		}
		slices.Sort(numbers)
		seasons := []any{}
		for _, n := range numbers {
			seasons = append(seasons, map[string]any{"content_id": fmt.Sprintf("%s:s%d", id, n), "season_number": n})
		}
		send(map[string]any{"items": seasons})
	case strings.HasPrefix(path, "/catalog/series/") && strings.HasSuffix(path, "/episodes"):
		id, number, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(path, "/catalog/series/"), "/episodes"), "/seasons/")
		episodes := []any{}
		for _, v := range f.item(id).videos {
			if v.missing || fmt.Sprint(v.season) != number {
				continue
			}
			for e := v.episode; e <= max(v.episode, v.last); e++ {
				episodes = append(episodes, map[string]any{"season_number": v.season, "episode_number": e, "files": []any{map[string]string{"file_id": v.id}}})
			}
		}
		send(map[string]any{"items": episodes})
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

// catalog answers one page. As in Silo, a cursor names the last row of its
// page and leaves out items added after the first page.
func (f *fakeSilo) catalog(w http.ResponseWriter, q url.Values) {
	sort, cursor := q.Get("sort"), q.Get("cursor")
	f.listings = append(f.listings, strings.TrimSpace(sort+" "+cursor))
	if f.refuseNewest && sort != "title" {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	shown := slices.DeleteFunc(slices.Clone(f.items), func(i *fakeItem) bool { return i.hidden })
	size, after := len(shown), ""
	if cursor != "" {
		n, id, _ := strings.Cut(cursor, "/")
		size, _ = strconv.Atoi(n)
		after = id
	}
	items := shown[:min(size, len(shown))]
	if sort == "-added_at" {
		slices.Reverse(items)
	}
	total := len(items)
	if after != "" {
		items = items[slices.IndexFunc(items, func(i *fakeItem) bool { return i.id == after })+1:]
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	page := map[string]any{"has_more": len(items) > limit}
	if len(items) > limit {
		items = items[:limit]
		page["next_cursor"] = fmt.Sprintf("%d/%s", size, items[limit-1].id)
	}
	rows := []any{}
	for _, item := range items {
		rows = append(rows, map[string]any{"content_id": item.id, "type": item.kind, "title": item.title, "tvdb_id": item.tvdb})
	}
	json.NewEncoder(w).Encode(map[string]any{"items": rows, "page": page, "total": total, "total_exact": !f.inexact})
}

type fakeProvider struct {
	staged     string
	calls      atomic.Int32
	selectErr  error
	fetchErr   error
	candidates []Candidate
	// claims lists the series the provider claims, for AnimeThemes fakes.
	claims map[string]bool
	// onSelect and onFetch, if set, run before a target's candidates are
	// chosen and before a download.
	onSelect func(Target)
	onFetch  func()
}

func (f *fakeProvider) Select(_ context.Context, t Target) ([]Candidate, error) {
	if f.onSelect != nil {
		f.onSelect(t)
	}
	if f.selectErr != nil {
		return nil, f.selectErr
	}
	if f.claims != nil && t.Season == nil {
		return nil, nil
	}
	if f.candidates != nil {
		return f.candidates, nil
	}
	return []Candidate{{ID: "fixture-" + t.Item.ID, Title: "Fixture " + t.Item.Title, Extension: "ogg", Provenance: "controlled fixture"}}, nil
}

func (f *fakeProvider) Fetch(context.Context, Candidate) (*provider.StagedAudio, error) {
	f.calls.Add(1)
	if f.onFetch != nil {
		f.onFetch()
	}
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return &provider.StagedAudio{Path: f.staged, Format: "mp3"}, nil
}

func (f *fakeProvider) Claims(_ context.Context, targets []Target) (bool, error) {
	return f.claims[targets[0].Item.ID], nil
}

func stagedAudio(t *testing.T) string {
	t.Helper()
	stage := filepath.Join(t.TempDir(), "audio.bin")
	if err := os.WriteFile(stage, []byte(fmt.Sprintf("validated audio fixture %d", time.Now().UnixNano())), 0600); err != nil {
		t.Fatal(err)
	}
	return stage
}

// newTestServer returns a server for silo with the given providers; anime
// may be nil. The settings use every movie and series library.
func newTestServer(t *testing.T, silo *fakeSilo, general, anime Provider) (*Server, Config) {
	t.Helper()
	var animeFactory Factory
	if anime != nil {
		animeFactory = func(Config) (Provider, error) { return anime, nil }
	}
	s := New(&pluginv1.PluginManifest{PluginId: "test.plugin"}, func(Config) (Provider, error) { return general, nil }, animeFactory)
	s.confirmWaits = []time.Duration{5 * time.Millisecond, 20 * time.Millisecond}
	t.Cleanup(func() { _ = s.Close() })
	cfg := Defaults()
	cfg.BaseURL, cfg.APIKey, cfg.ProfileID, cfg.StateDir = silo.URL, "fixture-secret", "primary", t.TempDir()
	return s, cfg
}

// lookupProvider is a general provider that asks an outside service.
type lookupProvider struct {
	fakeProvider
	selects int
	// current replaces the candidate at download time when set.
	current    *Candidate
	confirmErr error
	confirms   int
	runs       []bool
	fresh      []bool
	ended      []bool
}

func (p *lookupProvider) UsesLookup(t Target) bool { return t.Item.Title != "No lookup" }
func (p *lookupProvider) BeginRun(full, fresh bool) {
	p.runs, p.fresh = append(p.runs, full), append(p.fresh, fresh)
}
func (p *lookupProvider) EndRun(complete bool) error {
	p.ended = append(p.ended, complete)
	return nil
}
func (p *lookupProvider) Status() []string { return []string{"lookup status"} }

func (p *lookupProvider) Select(ctx context.Context, t Target) ([]Candidate, error) {
	p.selects++
	return p.fakeProvider.Select(ctx, t)
}

func (p *lookupProvider) Confirm(_ context.Context, _ Target, c Candidate) (Candidate, error) {
	p.confirms++
	if p.confirmErr != nil {
		return c, p.confirmErr
	}
	if p.current != nil {
		return *p.current, nil
	}
	return c, nil
}
