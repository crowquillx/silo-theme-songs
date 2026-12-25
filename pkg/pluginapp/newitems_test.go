package pluginapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
	"google.golang.org/protobuf/types/known/structpb"
)

// listOnly adds n movies the tests only list, "m0" being the oldest.
func (f *fakeSilo) listOnly(n int) (ids []string) {
	for i := range n {
		id := fmt.Sprintf("m%d", i)
		ids = append(ids, id)
		f.items = append(f.items, &fakeItem{id: id, kind: "movie", title: id})
	}
	return ids
}

func without(ids []string, drop ...string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(drop, id) })
}

func TestListNew(t *testing.T) {
	for _, c := range []struct {
		name string
		// unknown items are in Silo and not known; removed ones are the
		// reverse.
		unknown, removed []string
		last             *listed
		silo             func(*fakeSilo)
		want             listed
		pages            int
	}{
		{name: "nothing new", last: &listed{}, pages: 1},
		{name: "newest new", unknown: []string{"m449", "m448"}, last: &listed{}, want: listed{Unread: []string{"m449", "m448"}}, pages: 1},
		{name: "new item among known ones", unknown: []string{"m220"}, last: &listed{}, want: listed{Unread: []string{"m220"}}, pages: 3},
		{name: "old item left unread", unknown: []string{"m3"}, last: &listed{Unread: []string{"m3"}}, want: listed{Unread: []string{"m3"}}, pages: 5},
		{name: "removal hides nothing left unread", unknown: []string{"m3"}, removed: []string{"gone"}, last: &listed{Unread: []string{"m3"}}, want: listed{Unread: []string{"m3"}, Gone: []string{"gone"}}, pages: 5},
		{name: "unread item removed", last: &listed{Unread: []string{"gone"}}, pages: 5},
		{name: "removal", unknown: []string{"m449"}, removed: []string{"gone"}, last: &listed{}, want: listed{Unread: []string{"m449"}, Gone: []string{"gone"}}, pages: 5},
		{name: "after a removal was seen", unknown: []string{"m449"}, removed: []string{"gone"}, last: &listed{Gone: []string{"gone"}}, want: listed{Unread: []string{"m449"}, Gone: []string{"gone"}}, pages: 1},
		{name: "removed item came back", last: &listed{Gone: []string{"m449"}}, pages: 1},
		{name: "old removed item came back", last: &listed{Gone: []string{"m3"}}, pages: 5},
		{name: "saved by an earlier release", unknown: []string{"m3"}, removed: []string{"gone"}, want: listed{Unread: []string{"m3"}, Gone: []string{"gone"}}, pages: 5},
		{name: "sort refused", unknown: []string{"m449"}, last: &listed{}, silo: func(f *fakeSilo) { f.refuseNewest = true }, want: listed{Unread: []string{"m449"}}, pages: 6},
		{name: "total not exact", unknown: []string{"m449"}, last: &listed{}, silo: func(f *fakeSilo) { f.inexact = true }, want: listed{Unread: []string{"m449"}}, pages: 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			silo := newFakeSilo(t, "movies")
			ids := silo.listOnly(450)
			if c.silo != nil {
				c.silo(silo)
			}
			saved := schedule{Known: map[string][]string{"lib": append(without(ids, c.unknown...), c.removed...)}}
			if c.last != nil {
				saved.Listed = map[string]listed{"lib": *c.last}
			}
			got, err := listNewFrom(t, silo, saved)
			if err != nil || !slices.Equal(got.Unread, c.want.Unread) || !slices.Equal(got.Gone, c.want.Gone) || len(silo.listings) != c.pages {
				t.Fatalf("got %+v, %v in %d pages, want %+v in %d", got, err, len(silo.listings), c.want, c.pages)
			}
		})
	}
}

// Some items leave a library without being counted as missing. One can hide an
// old item that returned, but not for more than maxShortListings listings.
func TestShortListingsEndInAWholeOne(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	ids := silo.listOnly(450)
	cfg := Config{StateDir: t.TempDir()}
	if err := writeSchedule(cfg.StateDir, schedule{Version: 1, Known: map[string][]string{"lib": append(without(ids, "m3"), "gone")}, Listed: map[string]listed{"lib": {}}}); err != nil {
		t.Fatal(err)
	}
	for i := 1; ; i++ {
		saved, err := readSchedule(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		got, err := listNewFrom(t, silo, saved)
		if err != nil {
			t.Fatal(err)
		}
		if err := recordListing(cfg, map[string]listed{"lib": got}); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(got.Unread, "m3") {
			if i != maxShortListings+1 || got.Short != 0 || !slices.Equal(got.Gone, []string{"gone"}) {
				t.Fatalf("listing %d: %+v", i, got)
			}
			return
		}
		if i > maxShortListings || got.Short != i {
			t.Fatalf("listing %d missed the item: %+v", i, got)
		}
	}
}

func listNewFrom(t *testing.T, silo *fakeSilo, saved schedule) (listed, error) {
	t.Helper()
	api, err := siloapi.New(silo.URL, "fixture-secret", "primary")
	if err != nil {
		t.Fatal(err)
	}
	return listNew(context.Background(), api, siloapi.Library{ID: "lib", Type: "movies"}, saved)
}

// New items can fill whole pages. A page of only new items never ends the
// listing, even when a removed item makes the numbers add up.
func TestListNewReadsEveryPageOfNewItems(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	ids := silo.listOnly(450)
	saved := schedule{Known: map[string][]string{"lib": append(slices.Clone(ids[:349]), "gone")}, Listed: map[string]listed{"lib": {}}}
	got, err := listNewFrom(t, silo, saved)
	if err != nil || len(got.Unread) != 101 || !slices.Contains(got.Unread, "m349") {
		t.Fatalf("%d of 101 new items, %v", len(got.Unread), err)
	}
}

func TestItemAddedWhilePagingIsFoundByItsOwnScan(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	ids := silo.listOnly(450)
	added := false
	silo.served = func(path string) {
		if path == "/catalog" && len(silo.listings) == 2 && !added {
			added = true
			silo.items = append(silo.items, &fakeItem{id: "late", kind: "movie", title: "late"})
		}
	}
	// Two pages of new items, so that the listing has a second page.
	saved := schedule{Known: map[string][]string{"lib": ids[:300]}, Listed: map[string]listed{"lib": {}}}
	got, err := listNewFrom(t, silo, saved)
	if err != nil || len(got.Unread) != 150 {
		t.Fatalf("%d of 150 new items, %v", len(got.Unread), err)
	}
	saved.Known["lib"], saved.Listed["lib"], silo.listings = ids, listed{}, nil
	got, err = listNewFrom(t, silo, saved)
	if err != nil || !slices.Equal(got.Unread, []string{"late"}) || len(silo.listings) != 1 {
		t.Fatalf("late item: %+v, %v in %d pages", got, err, len(silo.listings))
	}
}

// newItemServer returns a server whose last full run knows the given items.
func newItemServer(t *testing.T, silo *fakeSilo, p *fakeProvider, known []string, l listed) (*Server, Config) {
	t.Helper()
	s, cfg := newTestServer(t, silo, p, nil)
	s.auto, s.startDelay, s.scanDelay = true, time.Hour, 5*time.Millisecond
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := writeSchedule(cfg.StateDir, schedule{LastFullRun: time.Now(), Settings: s.cfg.fingerprint(), Known: map[string][]string{"lib": known}, Listed: map[string]listed{"lib": l}}); err != nil {
		t.Fatal(err)
	}
	return s, cfg
}

func scanEvent(s *Server) {
	payload, _ := structpb.NewStruct(map[string]any{"raw": "lib"})
	s.HandleEvent(context.Background(), &pluginv1.HandleEventRequest{EventName: eventScanComplete, Payload: payload})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// catalogPages counts the catalog pages asked for so far.
func (f *fakeSilo) catalogPages() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.listings)
}

func knows(cfg Config, id string) bool {
	saved, err := readSchedule(cfg.StateDir)
	return err == nil && slices.Contains(saved.Known["lib"], id)
}

// A connection that breaks for good in the middle of a listing starts no run
// from half a list, and the library is listed again later without another
// scan.
func TestListingBrokenMidwayIsRepeated(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	ids := silo.listOnly(250)
	silo.addMovie("movie:new", "New")
	var broken atomic.Bool
	broken.Store(true)
	var dropped atomic.Int32
	silo.drop = func(path string) bool {
		if path == "/catalog" && len(silo.listings) > 0 && broken.Load() {
			dropped.Add(1)
			return true
		}
		return false
	}
	// A removal makes the listing longer than one page.
	s, cfg := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, append(ids, "gone"), listed{})
	scanEvent(s)
	eventually(t, "the listing did not break", func() bool { return dropped.Load() >= 3 })
	if knows(cfg, "movie:new") || !s.newReport.At.IsZero() {
		t.Fatal("a run started from half a list")
	}
	broken.Store(false)
	eventually(t, "the scan was forgotten", func() bool { return knows(cfg, "movie:new") })
}

// Events while a run is active, such as those of the scans it requests,
// cause no requests. The library is listed once after the run.
func TestEventsDuringRunCauseOneListingAfterIt(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	ids := silo.listOnly(250)
	s, cfg := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, ids, listed{})
	run := &job{done: make(chan struct{}), cancel: func() {}}
	s.mu.Lock()
	s.jobs["sync"] = run
	s.mu.Unlock()
	silo.addMovie("movie:new", "New")
	for range 10 {
		scanEvent(s)
		time.Sleep(7 * time.Millisecond)
	}
	if n := silo.apiCalls.Load(); n != 0 {
		t.Fatalf("%d requests while a run was active", n)
	}
	s.forget(run)
	eventually(t, "the scans were forgotten", func() bool { return knows(cfg, "movie:new") })
	if n := silo.catalogPages(); n != 1 {
		t.Fatalf("%d catalog pages after the run", n)
	}
}

// An event that arrives during a listing is looked at after the run that
// listing starts, not joined to it and lost.
func TestScanDuringListingIsNotLost(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	s, cfg := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil, listed{})
	silo.addMovie("movie:1", "First")
	second := make(chan struct{})
	silo.served = func(path string) {
		if path == "/catalog" && len(silo.listings) == 1 {
			// Long enough for the next look's timer to fire.
			scanEvent(s)
			time.Sleep(20 * time.Millisecond)
			close(second)
		}
	}
	scanEvent(s)
	<-second
	silo.addMovie("movie:2", "Second")
	eventually(t, "an item was lost", func() bool { return knows(cfg, "movie:1") && knows(cfg, "movie:2") })
}

// An item whose read fails stays unread in the schedule until a run reads it.
func TestUnreadItemIsRetriedDespiteRemoval(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	silo.addMovie("movie:old", "Old")
	silo.addMovie("movie:gone", "Gone")
	silo.failed = "/catalog/items/movie:old"
	s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	s.Execute(ctx, "sync", nil)
	saved, err := readSchedule(cfg.StateDir)
	if err != nil || !slices.Equal(saved.Listed["lib"].Unread, []string{"movie:old"}) || knows(cfg, "movie:old") {
		t.Fatalf("after the full run: %+v, %v", saved.Listed, err)
	}
	// Newer known items put the unread one on the second page.
	if err := recordRun(s.cfg, false, map[string][]string{"lib": silo.listOnly(120)}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	silo.mu.Lock()
	silo.failed = ""
	silo.items = slices.DeleteFunc(silo.items, func(i *fakeItem) bool { return i.id == "movie:gone" })
	silo.mu.Unlock()
	s.mu.Lock()
	s.auto, s.scanDelay = true, time.Millisecond
	s.mu.Unlock()
	scanEvent(s)
	eventually(t, "the unread item was not retried", func() bool { return knows(cfg, "movie:old") })
	saved, _ = readSchedule(cfg.StateDir)
	if l := saved.Listed["lib"]; len(l.Unread) != 0 || !slices.Equal(l.Gone, []string{"movie:gone"}) {
		t.Fatalf("after the retry: %+v", l)
	}
}

// 0.4.3 and earlier read the schedule without the listing and drop it when
// they save.
func TestScheduleWorksWithEarlierReleases(t *testing.T) {
	dir := t.TempDir()
	want := schedule{Version: 1, LastFullRun: time.Now().UTC(), Settings: "s", Known: map[string][]string{"lib": {"a"}}, Listed: map[string]listed{"lib": {Unread: []string{"b"}}}}
	if err := writeSchedule(dir, want); err != nil {
		t.Fatal(err)
	}
	var old struct {
		Version     int                 `json:"version"`
		LastFullRun time.Time           `json:"last_full_run"`
		Settings    string              `json:"settings"`
		Known       map[string][]string `json:"known"`
	}
	path := filepath.Join(dir, scheduleFile)
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &old); err != nil || old.Version != 1 || !old.LastFullRun.Equal(want.LastFullRun) || old.Settings != "s" || !maps.EqualFunc(old.Known, want.Known, slices.Equal) {
		t.Fatalf("an earlier release reads %+v, %v", old, err)
	}
	data, _ = json.Marshal(old)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readSchedule(dir); err != nil || got.Listed != nil || !slices.Equal(got.Known["lib"], []string{"a"}) {
		t.Fatalf("after an earlier release: %+v, %v", got, err)
	}
}

// A run that is stopped or cannot read an item leaves it unread.
func TestStoppedRunLeavesItemsUnread(t *testing.T) {
	cfg := Config{StateDir: t.TempDir()}
	full := map[string][]string{"lib": {"a"}, "other": {"x"}}
	if err := errors.Join(
		recordRun(cfg, true, full, nil, nil, []string{"lib", "other"}),
		recordListing(cfg, map[string]listed{"lib": {Unread: []string{"b", "c"}}}),
		recordRun(cfg, false, map[string][]string{"lib": {"b"}}, nil, nil, []string{"lib", "other"}),
	); err != nil {
		t.Fatal(err)
	}
	saved, _ := readSchedule(cfg.StateDir)
	if !slices.Equal(saved.Known["lib"], []string{"a", "b"}) || !slices.Equal(saved.Listed["lib"].Unread, []string{"c"}) {
		t.Fatalf("%+v", saved)
	}
	// A full run that could not read the library keeps what was known of it.
	if err := recordRun(cfg, true, map[string][]string{"other": {"x"}}, nil, nil, []string{"lib", "other"}); err != nil {
		t.Fatal(err)
	}
	saved, _ = readSchedule(cfg.StateDir)
	if !slices.Equal(saved.Known["lib"], []string{"a", "b"}) || !slices.Equal(saved.Listed["lib"].Unread, []string{"c"}) {
		t.Fatalf("after a full run without the library: %+v", saved)
	}
}

func changeEvent(s *Server, added, missing int) {
	payload, _ := structpb.NewStruct(map[string]any{"library_id": "lib", "reason": "scan", "new": added, "missing": missing})
	s.HandleEvent(context.Background(), &pluginv1.HandleEventRequest{EventName: eventLibraryChanged, Payload: payload})
}

// Silo gives an item whose files return its old date. When another item left
// the library, the numbers add up without it, so a scan that reported missing
// files makes the next listing a whole one, also after a restart.
func TestRemovalDoesNotHideReturnedItem(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	silo.addMovie("movie:returned", "Returned")
	ids := silo.listOnly(150)
	s, cfg := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, append(ids, "gone"), listed{})
	changeEvent(s, 0, 1)
	time.Sleep(30 * time.Millisecond)
	if n := silo.apiCalls.Load(); n != 0 {
		t.Fatalf("%d requests for a removal alone", n)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	p := &fakeProvider{staged: stagedAudio(t)}
	s, _ = newTestServer(t, silo, p, nil)
	s.auto, s.startDelay, s.scanDelay = true, time.Hour, 5*time.Millisecond
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	silo.addMovie("movie:new", "New")
	changeEvent(s, 1, 0)
	eventually(t, "the new item was not found", func() bool { return knows(cfg, "movie:new") })
	if !knows(cfg, "movie:returned") {
		t.Fatal("the removal hid the item that returned")
	}
	saved, _ := readSchedule(cfg.StateDir)
	if l := saved.Listed["lib"]; !slices.Equal(l.Gone, []string{"gone"}) || l.Removals != saved.Removals["lib"] {
		t.Fatalf("after the whole listing: %+v of %v removals", l, saved.Removals)
	}
	// The next listing stops early again.
	eventually(t, "the run did not end", func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return len(s.jobs) == 0
	})
	before := silo.catalogPages()
	silo.addMovie("movie:newer", "Newer")
	changeEvent(s, 1, 0)
	eventually(t, "the newer item was not found", func() bool { return knows(cfg, "movie:newer") })
	if n := silo.catalogPages() - before; n != 1 {
		t.Fatalf("%d pages for the next new item", n)
	}
}

// A removal reported while a run or listing reads the library may be missing
// from what it read, so it still counts afterwards.
func TestRemovalDuringReadStillCounts(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	silo.addMovie("movie:1", "First")
	s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
	s.auto, s.startDelay, s.scanDelay = true, time.Hour, time.Hour
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	silo.served = func(path string) {
		if path == "/catalog" {
			changeEvent(s, 0, 1)
		}
	}
	stale := func(what string) {
		t.Helper()
		saved, err := readSchedule(cfg.StateDir)
		if l, ok := saved.Listed["lib"]; err != nil || !ok || l.Removals >= saved.Removals["lib"] {
			t.Fatalf("%s forgot the removal: %+v, %v", what, saved, err)
		}
	}
	s.Execute(ctx, "sync", nil)
	stale("full run")
	s.mu.Lock()
	s.scanned["lib"] = true
	s.mu.Unlock()
	s.runNewItems(ctx)
	stale("listing")
}

// Silo stops a plugin after 30 idle minutes. However long each look takes, the
// host is called before every retry and while a look lasts.
func TestListingRetriesKeepPluginAlive(t *testing.T) {
	fresh := New(nil, nil, nil)
	for _, wait := range lookRetryWaits {
		if idle := fresh.keepAliveEvery + wait*fresh.scanDelay; idle >= 28*time.Minute {
			t.Fatalf("idle for %v before a retry", idle)
		}
	}
	silo := newFakeSilo(t, "movies")
	silo.failed = "/catalog"
	s, _ := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil, listed{})
	var calls atomic.Int32
	s.mu.Lock()
	s.scanDelay, s.keepAliveEvery = time.Millisecond, time.Hour
	s.keepAlive = func(context.Context) error { calls.Add(1); return nil }
	s.mu.Unlock()
	scanEvent(s)
	eventually(t, "the listing was not retried", func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.lookRetries == len(lookRetryWaits) && !s.looking && int(calls.Load()) == len(lookRetryWaits)
	})
}

func TestLongListingKeepsPluginAlive(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	s, _ := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil, listed{})
	var calls atomic.Int32
	s.mu.Lock()
	s.scanned["lib"], s.keepAliveEvery = true, 5*time.Millisecond
	s.keepAlive = func(context.Context) error { calls.Add(1); return nil }
	s.mu.Unlock()
	silo.mu.Lock() // the fake answers nothing until this is released
	release := sync.OnceFunc(silo.mu.Unlock)
	defer release()
	done := make(chan struct{})
	go func() { s.runNewItems(context.Background()); close(done) }()
	eventually(t, "no keepalive while the listing lasts", func() bool { return calls.Load() >= 2 })
	release()
	<-done
}

// A listing that keeps failing is not repeated forever. The next scan still
// asks for it.
func TestFailedListingRetriesEnd(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	silo.failed = "/catalog"
	s, cfg := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil, listed{})
	s.mu.Lock()
	s.scanDelay = time.Millisecond
	s.mu.Unlock()
	scanEvent(s)
	eventually(t, "the listing was not retried", func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.lookRetries == len(lookRetryWaits) && !s.looking
	})
	time.Sleep(150 * time.Millisecond) // the last retry waits 8 ms
	n := silo.apiCalls.Load()
	time.Sleep(200 * time.Millisecond)
	if more := silo.apiCalls.Load() - n; more != 0 {
		t.Fatalf("%d requests after the last retry", more)
	}
	silo.mu.Lock()
	silo.failed = ""
	silo.mu.Unlock()
	silo.addMovie("movie:new", "New")
	scanEvent(s)
	eventually(t, "the next scan was ignored", func() bool { return knows(cfg, "movie:new") })
}
