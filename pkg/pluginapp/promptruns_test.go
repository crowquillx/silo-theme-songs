package pluginapp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// promptPlan returns a server that plans looks and makes no requests: a look
// ends at once without a client. Its saved scan count grows once per look, so
// it counts the looks that events caused.
func promptPlan(t *testing.T, cfg Config) (s *Server, looks func() int) {
	t.Helper()
	cfg.StateDir = t.TempDir()
	s = New(nil, nil, nil)
	s.auto, s.active, s.general, s.cfg = true, true, &source{}, cfg
	return s, func() int {
		saved, err := readSchedule(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		n := saved.Scans["lib"]
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.scanned["lib"] {
			n-- // still waiting
		}
		return n
	}
}

// These run in simulated time, with the real waits.
func TestPromptLookTimes(t *testing.T) {
	for _, c := range []struct {
		name        string
		events      int
		gap         time.Duration
		limit       int
		during, all int
	}{
		{"one scan", 1, 0, 0, 0, 1},
		{"a burst", 30, time.Second, 0, 0, 1},
		{"scans every 45 s for 30 minutes", 40, 45 * time.Second, 0, 13, 14},
		{"scans every 90 s", 10, 90 * time.Second, 0, 9, 10},
		// Every run may use the whole limit, so an import still gets one.
		{"with max_downloads", 40, 45 * time.Second, 5, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, looks := promptPlan(t, Config{MaxDownloads: c.limit})
				for i := range c.events {
					if i > 0 {
						time.Sleep(c.gap)
						synctest.Wait()
					}
					scanEvent(s)
				}
				during := looks()
				time.Sleep(time.Hour)
				synctest.Wait()
				if all := looks(); during != c.during || all != c.all {
					t.Fatalf("%d looks during the scans and %d in all, want %d and %d", during, all, c.during, c.all)
				}
			})
		})
	}
}

// Events during a run plan one look for after it, however long the run takes.
func TestPromptLookWaitsForRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, looks := promptPlan(t, Config{})
		run := &job{done: make(chan struct{}), cancel: func() {}}
		s.jobs["sync"] = run
		for range 40 {
			scanEvent(s)
			time.Sleep(30 * time.Second)
			synctest.Wait()
			if n := looks(); n != 0 {
				t.Fatalf("%d looks during the run", n)
			}
		}
		s.forget(run)
		time.Sleep(maxScanWait * s.scanDelay)
		synctest.Wait()
		if n := looks(); n != 1 {
			t.Fatalf("%d looks after the run", n)
		}
	})
}

// New settings drop the planned look. The time it was due does not make the
// next scan's look come at once.
func TestPromptLookAfterNewSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, looks := promptPlan(t, Config{})
		scanEvent(s)
		s.stopJobs()
		time.Sleep(time.Hour)
		scanEvent(s)
		time.Sleep(s.scanDelay - time.Second)
		synctest.Wait()
		if n := looks(); n != 0 {
			t.Fatalf("%d looks before the scans settled", n)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if n := looks(); n != 1 {
			t.Fatalf("%d looks", n)
		}
	})
}

// A theme appears while scans keep coming in.
func TestPromptRunDuringSteadyScans(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	s, cfg := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil, listed{})
	s.mu.Lock()
	s.scanDelay = 150 * time.Millisecond
	s.mu.Unlock()
	silo.addMovie("movie:new", "New")
	eventually(t, "no run while scans kept coming", func() bool {
		scanEvent(s)
		return knows(cfg, "movie:new")
	})
}

// The scans a run requests for its own themes cause one more look and no run.
func TestPromptOwnThemeScansCauseNoRun(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	p := &fakeProvider{staged: stagedAudio(t)}
	s, cfg := newItemServer(t, silo, p, nil, listed{})
	silo.addMovie("movie:1", "First")
	silo.addMovie("movie:2", "Second")
	runs := 0
	silo.served = func(path string) {
		switch path {
		case "/scan":
			scanEvent(s)
		case "/catalog/themes/capabilities":
			runs++
		}
	}
	scanEvent(s)
	settled := func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		saved, err := readSchedule(cfg.StateDir)
		return err == nil && len(s.jobs) == 0 && !s.looking && len(s.scanned) == 0 && len(saved.pending()) == 0 && slices.Contains(saved.Known["lib"], "movie:2")
	}
	eventually(t, "the scans did not settle", settled)
	time.Sleep(50 * time.Millisecond)
	pages := silo.catalogPages()
	silo.mu.Lock()
	defer silo.mu.Unlock()
	if runs != 1 || pages != 2 || p.calls.Load() != 2 {
		t.Fatalf("%d runs, %d catalog pages, %d downloads", runs, pages, p.calls.Load())
	}
}

// promptLook looks at the library now, as if scans had settled or not.
func promptLook(t *testing.T, s *Server, settled bool) {
	t.Helper()
	s.mu.Lock()
	s.scanned["lib"] = true
	s.lastScan = time.Now()
	if settled {
		s.lastScan = time.Time{}
	}
	s.mu.Unlock()
	s.runNewItems(s.jobCtx)
	eventually(t, "the run did not end", func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return len(s.jobs) == 0
	})
}

// A series found in the middle of an import gains seasons later. It is read
// once more when the scans have settled, also after a restart.
func TestPromptRunReadsGrowingSeriesAgain(t *testing.T) {
	for _, restart := range []bool{false, true} {
		silo := newFakeSilo(t, "series")
		show := silo.addSeries("series:1", "Show", "100")
		p := &fakeProvider{claims: map[string]bool{"series:1": true}, staged: stagedAudio(t)}
		open := func(cfg Config) (*Server, Config) {
			s, fresh := newTestServer(t, silo, &fakeProvider{}, p)
			if cfg.StateDir == "" {
				cfg = fresh
			}
			s.auto, s.startDelay, s.scanDelay = true, time.Hour, time.Hour
			if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
			return s, cfg
		}
		s, cfg := open(Config{})
		if err := writeSchedule(cfg.StateDir, schedule{LastFullRun: time.Now(), Settings: s.cfg.fingerprint(), Listed: map[string]listed{"lib": {}}}); err != nil {
			t.Fatal(err)
		}
		promptLook(t, s, false)
		if p.calls.Load() != 1 || !knows(cfg, "series:1") {
			t.Fatalf("%d downloads in the middle of the import", p.calls.Load())
		}
		s.mu.RLock()
		planned := s.scanned["lib"] && s.scanTimer != nil
		s.mu.RUnlock()
		if saved, _ := readSchedule(cfg.StateDir); !planned || !slices.Equal(saved.pending(), []string{"lib"}) {
			t.Fatalf("no later look: planned %v, saved %+v", planned, saved)
		}
		season := silo.addSeason(show, 2)
		if restart {
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, _ = open(cfg)
		}
		promptLook(t, s, true)
		if len(themeFiles(t, season)) != 1 {
			t.Fatal("the season that came later has no theme")
		}
		if saved, _ := readSchedule(cfg.StateDir); len(saved.pending()) != 0 || !knows(cfg, "series:1") {
			t.Fatalf("after the import: %+v", saved)
		}
	}
}

// Of the movies read in the middle of an import, only one without a theme is
// read again, and one that left the library does no harm.
func TestPromptRunReadsMoviesAgainOnlyWithoutTheme(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	p := &fakeProvider{staged: stagedAudio(t)}
	s, cfg := newItemServer(t, silo, p, nil, listed{})
	s.scanDelay = time.Hour
	silo.addMovie("movie:1", "First")
	promptLook(t, s, false)
	p.candidates = []Candidate{}
	silo.addMovie("movie:2", "Second")
	silo.addMovie("movie:gone", "Gone")
	promptLook(t, s, false)
	reads := map[string]int{}
	silo.mu.Lock()
	silo.items = silo.items[:2]
	silo.served = func(path string) {
		if strings.HasSuffix(path, "/files") {
			reads[path]++
		}
	}
	silo.mu.Unlock()
	p.candidates = nil
	promptLook(t, s, true)
	silo.mu.Lock()
	defer silo.mu.Unlock()
	if len(reads) != 1 || reads["/admin/items/movie:2/files"] == 0 || p.calls.Load() != 2 {
		t.Fatalf("read again: %v, %d downloads", reads, p.calls.Load())
	}
	if saved, _ := readSchedule(cfg.StateDir); len(saved.pending()) != 0 || !slices.Contains(saved.Known["lib"], "movie:1") || !slices.Contains(saved.Known["lib"], "movie:2") {
		t.Fatalf("after the import: %+v", saved)
	}
}

// A look that fails in the middle of an import uses up none of the retries
// that follow the import, and the next one waits longer.
func TestPromptLookFailsDuringImport(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	silo.failed = "/libraries"
	s, cfg := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil, listed{})
	s.scanDelay = time.Hour
	silo.addMovie("movie:new", "New")
	scanEvent(s)
	s.mu.Lock()
	s.scanTimer.Stop() // as when it fired
	s.mu.Unlock()
	s.runNewItems(s.jobCtx)
	s.mu.RLock()
	failed, retries, waiting := s.lookFailed, s.lookRetries, s.scanned["lib"]
	s.mu.RUnlock()
	if saved, _ := readSchedule(cfg.StateDir); !failed || retries != 0 || !waiting || len(saved.pending()) != 1 {
		t.Fatalf("failed %v, %d retries used, waiting %v, saved %+v", failed, retries, waiting, saved)
	}
	scanEvent(s)
	s.mu.RLock()
	most := s.lookBy.Sub(s.lastScan)
	s.mu.RUnlock()
	if most != maxScanWaitFailed*s.scanDelay {
		t.Fatalf("next look within %v", most)
	}
	silo.mu.Lock()
	silo.failed = ""
	silo.mu.Unlock()
	promptLook(t, s, true)
	if saved, _ := readSchedule(cfg.StateDir); len(saved.pending()) != 0 || !knows(cfg, "movie:new") || s.lookFailed {
		t.Fatalf("after Silo came back: %+v", saved)
	}
}

// promptRestart starts the plugin again over the state it had when it was
// killed, and waits until the new movie was handled.
func promptRestart(t *testing.T, silo *fakeSilo, killed []byte, cfg Config) *Server {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cfg.StateDir, scheduleFile), killed, 0600); err != nil {
		t.Fatal(err)
	}
	if knows(cfg, "movie:new") {
		t.Fatal("the movie was handled before the kill")
	}
	s, _ := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
	s.auto, s.startDelay, s.scanDelay = true, 5*time.Millisecond, 5*time.Millisecond
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	s.activate()
	eventually(t, "the scan was forgotten", func() bool { return knows(cfg, "movie:new") })
	return s
}

// Silo can stop the plugin at any moment. What a scan found is handled when
// the plugin runs again.
func TestPromptScanSurvivesKill(t *testing.T) {
	for _, when := range []string{"wait", "listing", "download"} {
		t.Run(when, func(t *testing.T) {
			silo := newFakeSilo(t, "movies")
			p := &fakeProvider{staged: stagedAudio(t)}
			s, cfg := newItemServer(t, silo, p, nil, listed{})
			silo.addMovie("movie:new", "New")
			killed := make(chan []byte, 1)
			kill := func() {
				data, _ := os.ReadFile(filepath.Join(cfg.StateDir, scheduleFile))
				select {
				case killed <- data:
				default:
				}
			}
			switch when {
			case "wait":
				s.scanDelay = time.Hour
			case "listing":
				silo.served = func(path string) {
					if path == "/catalog" {
						kill()
					}
				}
			case "download":
				p.onFetch = kill
			}
			scanEvent(s)
			if when == "wait" {
				kill()
			}
			state := <-killed
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			silo.mu.Lock()
			silo.served = nil
			silo.mu.Unlock()
			promptRestart(t, silo, state, cfg)
			// Handled once: nothing is left for the start after this one.
			if saved, _ := readSchedule(cfg.StateDir); len(saved.pending()) != 0 {
				t.Fatalf("still pending: %+v", saved)
			}
		})
	}
}

// With new settings the full run they need handles the scan.
func TestPromptScanPendingWithNewSettings(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	s, cfg := newItemServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil, listed{})
	s.scanDelay = time.Hour
	silo.addMovie("movie:new", "New")
	scanEvent(s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	state, _ := os.ReadFile(filepath.Join(cfg.StateDir, scheduleFile))
	cfg.ExcludeItems = []string{"other"}
	s = promptRestart(t, silo, state, cfg)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.newReport.At.IsZero() || s.report.At.IsZero() {
		t.Fatalf("not one full run: %+v, %+v", s.report, s.newReport)
	}
}

func TestPromptPendingInOtherSchedules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, scheduleFile)
	cfg := Config{StateDir: dir}
	// Files of earlier releases have nothing pending.
	for _, old := range []string{
		`{"version":1,"last_full_run":"2026-12-01T00:00:00Z","settings":"s","known":{"lib":["a"]}}`,
		`{"version":1,"last_full_run":"2026-12-01T00:00:00Z","settings":"s","known":{"lib":["a"]},"listed":{"lib":{"unread":["b"],"short":2}},"removals":{"lib":1}}`,
	} {
		if err := os.WriteFile(path, []byte(old), 0600); err != nil {
			t.Fatal(err)
		}
		if saved, err := readSchedule(dir); err != nil || len(saved.pending()) != 0 || !slices.Equal(saved.Known["lib"], []string{"a"}) {
			t.Fatalf("%+v, %v", saved, err)
		}
	}
	// An earlier release reads the rest of a new file and drops what it does
	// not know.
	if err := recordScan(cfg, "lib"); err != nil {
		t.Fatal(err)
	}
	if err := recordListing(cfg, map[string]listed{"lib": {Unread: []string{"b"}, Due: true, Early: true, Again: []string{"a"}}}, nil); err != nil {
		t.Fatal(err)
	}
	var earlier struct {
		Version  int                 `json:"version"`
		Settings string              `json:"settings"`
		Known    map[string][]string `json:"known"`
		Listed   map[string]struct {
			Unread []string `json:"unread"`
		} `json:"listed"`
		Removals map[string]int `json:"removals"`
	}
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &earlier); err != nil || earlier.Version != 1 || earlier.Settings != "s" || !slices.Equal(earlier.Known["lib"], []string{"a"}) || !slices.Equal(earlier.Listed["lib"].Unread, []string{"b"}) || earlier.Removals["lib"] != 1 {
		t.Fatalf("an earlier release reads %+v, %v", earlier, err)
	}
	if saved, _ := readSchedule(dir); !slices.Equal(saved.pending(), []string{"lib"}) {
		t.Fatalf("not pending: %+v", saved)
	}
	// A damaged file is left for the full run it causes.
	for _, damaged := range []string{`{"version":1,"scans":"x"}`, `{"version":1,"sc`} {
		if err := os.WriteFile(path, []byte(damaged), 0600); err != nil {
			t.Fatal(err)
		}
		if err := recordScan(cfg, "lib"); err == nil {
			t.Fatal("a scan was added to a damaged schedule")
		}
		if data, _ := os.ReadFile(path); !bytes.Equal(data, []byte(damaged)) {
			t.Fatalf("overwritten: %s", data)
		}
	}
	silo := newFakeSilo(t, "movies")
	silo.addMovie("movie:new", "New")
	_, cfg = newTestServer(t, silo, &fakeProvider{}, nil)
	promptRestart(t, silo, []byte(`{"version":1,"sc`), cfg)
}

// A scan noted while a library is listed stays pending. So does a library
// nothing looked at.
func TestPromptLaterScanStaysPending(t *testing.T) {
	cfg := Config{StateDir: t.TempDir()}
	note := func(id string) {
		if err := recordScan(cfg, id); err != nil {
			t.Fatal(err)
		}
	}
	note("lib")
	note("other")
	before, _ := readSchedule(cfg.StateDir)
	note("lib")
	delete(before.Scans, "other")
	for range 2 {
		if err := recordListing(cfg, nil, before.Scans); err != nil {
			t.Fatal(err)
		}
		saved, _ := readSchedule(cfg.StateDir)
		if saved.Scans["lib"] != 2 || saved.Scans["other"] != 1 {
			t.Fatalf("%+v", saved.Scans)
		}
	}
}
