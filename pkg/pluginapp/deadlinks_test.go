package pluginapp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// linkProvider downloads one link per item and fails for the links in fails.
type linkProvider struct {
	lookupProvider
	links map[string]string // by item ID
	fails map[string]error  // by link
	// saved is what Select answers when it differs from links, as with a
	// ThemerrDB link that was replaced since it was saved.
	saved   map[string]string
	fetched []string
	after   func()
}

func linkCandidate(link string) Candidate {
	return Candidate{ID: "id-" + link, Title: link, URL: "https://youtu.be/" + link, Extension: "ogg", Provenance: "themerrdb", Extract: true}
}

func (p *linkProvider) Select(_ context.Context, t Target) ([]Candidate, error) {
	p.selects++
	if link := p.saved[t.Item.ID]; link != "" {
		return []Candidate{linkCandidate(link)}, nil
	}
	return []Candidate{linkCandidate(p.links[t.Item.ID])}, nil
}

func (p *linkProvider) Confirm(_ context.Context, t Target, _ Candidate) (Candidate, error) {
	p.confirms++
	return linkCandidate(p.links[t.Item.ID]), nil
}

func (p *linkProvider) Fetch(_ context.Context, c Candidate) (*provider.StagedAudio, error) {
	p.fetched = append(p.fetched, c.Title)
	if p.after != nil {
		p.after()
	}
	if err := p.fails[c.Title]; err != nil {
		return nil, err
	}
	return &provider.StagedAudio{Path: p.staged, Format: "mp3"}, nil
}

// took returns the links fetched since the last call.
func (p *linkProvider) took() string {
	out := strings.Join(p.fetched, " ")
	p.fetched = nil
	return out
}

func goneVideo() error {
	return &provider.GoneError{Err: &provider.Error{Code: provider.UnavailableMedia, Op: "YouTube video is unavailable"}}
}

// deadLinkServer has the movies m1 with a removed video and m2 with a good one.
func deadLinkServer(t *testing.T) (*Server, Config, *linkProvider, *fakeSilo) {
	t.Helper()
	silo := newFakeSilo(t, "movies")
	silo.addMovie("m1", "Movie 1")
	silo.addMovie("m2", "Movie 2")
	p := &linkProvider{links: map[string]string{"m1": "gone", "m2": "good"}, fails: map[string]error{"gone": goneVideo()}}
	p.staged = stagedAudio(t)
	s, cfg := newTestServer(t, silo, p, nil)
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	return s, cfg, p, silo
}

func syncOnce(s *Server) Report { return s.Execute(context.Background(), "sync", nil) }

func rowOf(t *testing.T, r Report, item string) Row {
	t.Helper()
	i := slices.IndexFunc(r.Rows, func(row Row) bool { return row.ItemID == item })
	if i < 0 {
		t.Fatalf("no row for %s: %+v", item, r.Rows)
	}
	return r.Rows[i]
}

// daysPass makes the saved links older.
func daysPass(t *testing.T, cfg Config, days float64) {
	t.Helper()
	d := openDeadLinks(cfg.StateDir, false)
	for key, l := range d.links {
		l.Tried -= int64(days * 24 * 60 * 60)
		d.links[key] = l
	}
	d.changed = true
	if err := d.save(); err != nil {
		t.Fatal(err)
	}
}

func savedDays(cfg Config) []int {
	days := []int{}
	for _, l := range readDeadLinks(cfg.StateDir) {
		days = append(days, l.Days)
	}
	return days
}

// The video is not asked for again before its time, also by a new process. The
// item stays in the report as a problem, and the ThemerrDB link is still
// confirmed on every run.
func TestGoneVideoWaitsForItsNextTry(t *testing.T) {
	s, cfg, p, silo := deadLinkServer(t)
	first := syncOnce(s)
	if got := p.took(); got != "gone good" || first.Downloaded != 1 || rowOf(t, first, "m1").NextTry == "" || rowOf(t, first, "m1").Reason != goneReason {
		t.Fatalf("first run fetched %q: %+v", got, first.Rows)
	}
	if info, err := os.Stat(filepath.Join(cfg.StateDir, deadLinksFile)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("saved links: %v %v", info, err)
	}
	next := readDeadLinks(cfg.StateDir)[deadLinkKey(linkCandidate("gone"))].date()
	for i := 0; i < 2; i++ {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if s, _ = newTestServer(t, silo, p, nil); s.ConfigureLocal(context.Background(), cfg) != nil {
			t.Fatal("restart failed")
		}
		confirms := p.confirms
		r := syncOnce(s)
		row := rowOf(t, r, "m1")
		if got := p.took(); got != "" || p.confirms != confirms+1 {
			t.Fatalf("fetched %q with %d confirmations", got, p.confirms-confirms)
		}
		if r.State != "needs_attention" || r.Downloaded != 0 || row.Action != "download_failed" || row.Reason != goneReason || row.NextTry != next {
			t.Fatalf("state %s, row %+v", r.State, row)
		}
	}
	// A daily run gets to the link a little sooner than the day before.
	daysPass(t, cfg, 0.99)
	syncOnce(s)
	if got := p.took(); got != "gone" || !slices.Equal(savedDays(cfg), []int{2}) {
		t.Fatalf("a day later: fetched %q, days %v", got, savedDays(cfg))
	}
	daysPass(t, cfg, 1)
	syncOnce(s)
	if got := p.took(); got != "" {
		t.Fatalf("fetched %q before its time", got)
	}
}

// A year of daily runs asks for a gone video 17 times, not 365.
func TestGoneVideoBacksOff(t *testing.T) {
	d := openDeadLinks(t.TempDir(), false)
	start := time.Now()
	var tries []int
	for day := 0; day < 365; day++ {
		d.now = func() time.Time { return start.Add(time.Duration(day)*24*time.Hour - time.Duration(day%3)*time.Hour/2) }
		d.tried = map[string]bool{}
		if d.skip(linkCandidate("gone")) == "" {
			tries = append(tries, day)
			_ = d.learn(linkCandidate("gone"), goneVideo())
		}
	}
	if len(tries) != 17 || !slices.Equal(tries[:8], []int{0, 1, 3, 7, 15, 31, 61, 91}) {
		t.Fatalf("%d tries: %v", len(tries), tries)
	}
}

func TestOtherFailuresAreNotRemembered(t *testing.T) {
	s, cfg, p, _ := deadLinkServer(t)
	failures := []error{
		&provider.Error{Code: provider.UnavailableMedia, Op: "YouTube video is unavailable"},
		&provider.Error{Code: provider.UnavailableMedia, Op: "YouTube reports the video unavailable"},
		&provider.Error{Code: provider.UnavailableMedia, Op: "extractor"},
		&provider.Error{Code: provider.UnavailableMedia, Op: "direct HTTP"},
		&provider.Error{Code: provider.InvalidAudio, Op: "ffprobe"},
		&provider.Error{Code: provider.LimitExceeded, Op: "staging"},
		context.DeadlineExceeded, context.Canceled, errors.New("disk full"),
	}
	for _, code := range []provider.Code{provider.RateLimited, provider.AuthenticationRequired, provider.Transient, provider.MissingTool, provider.ExtractorBroken} {
		failures = append(failures, &provider.Error{Code: code, Op: "test"})
	}
	for _, err := range failures {
		p.fails["gone"] = err
		for range 2 {
			r := syncOnce(s)
			if got := p.took(); !strings.HasPrefix(got, "gone") {
				t.Fatalf("%v: fetched %q", err, got)
			}
			if provider.IsCode(err, provider.ExtractorBroken) && rowOf(t, r, "m1").Reason != extractionPaused {
				t.Fatalf("paused row %+v", rowOf(t, r, "m1"))
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(cfg.StateDir, deadLinksFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("saved links: %v", err)
	}
	// Nor do they clear or lengthen what YouTube confirmed before.
	p.fails["gone"] = goneVideo()
	syncOnce(s)
	daysPass(t, cfg, 1)
	p.fails["gone"] = &provider.Error{Code: provider.RateLimited, Op: "test"}
	p.took()
	syncOnce(s)
	syncOnce(s)
	if got := p.took(); got != "gone gone" || !slices.Equal(savedDays(cfg), []int{1}) {
		t.Fatalf("fetched %q, days %v", got, savedDays(cfg))
	}
}

// The saved ThemerrDB link is days old, so only Confirm knows the new one.
func TestReplacedLinkIsTriedAtOnce(t *testing.T) {
	s, _, p, _ := deadLinkServer(t)
	syncOnce(s)
	p.took()
	p.saved = map[string]string{"m1": "gone"}
	p.links["m1"] = "new"
	r := syncOnce(s)
	if got := p.took(); got != "new" || r.Downloaded != 1 {
		t.Fatalf("fetched %q: %+v", got, r.Rows)
	}
}

// Download now tries every link once, also when two items share it. A try
// before its time does not make the wait longer, however often it is repeated.
func TestDownloadNowTriesGoneVideo(t *testing.T) {
	s, cfg, p, silo := deadLinkServer(t)
	silo.addMovie("m3", "Movie 3")
	p.links["m3"] = "gone"
	syncOnce(s)
	if got := p.took(); got != "gone good" {
		t.Fatalf("first run fetched %q", got)
	}
	for range 3 {
		if resp, err := s.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: "/run", Body: []byte("mode=sync")}); err != nil || resp.StatusCode != 303 {
			t.Fatal(resp, err)
		}
		s.mu.RLock()
		j := s.jobs["sync"]
		s.mu.RUnlock()
		if j != nil {
			<-j.done
		}
		s.work.Lock()
		got := p.took()
		s.work.Unlock()
		if got != "gone" || !slices.Equal(savedDays(cfg), []int{1}) {
			t.Fatalf("Download now fetched %q, days %v", got, savedDays(cfg))
		}
	}
	// A run for new items is not started by a person.
	s.Execute(context.Background(), "sync", map[string][]string{"lib": {"m3"}})
	if got := p.took(); got != "" {
		t.Fatalf("run for new items fetched %q", got)
	}
}

func TestWorkingVideoIsForgotten(t *testing.T) {
	s, cfg, p, _ := deadLinkServer(t)
	syncOnce(s)
	daysPass(t, cfg, 1)
	delete(p.fails, "gone")
	if r := syncOnce(s); r.Downloaded != 1 || len(savedDays(cfg)) != 0 {
		t.Fatalf("days %v, rows %+v", savedDays(cfg), r.Rows)
	}
}

func TestPreviewOfGoneVideoSavesNothing(t *testing.T) {
	s, cfg, p, _ := deadLinkServer(t)
	ctx := context.Background()
	file := filepath.Join(cfg.StateDir, deadLinksFile)
	s.Execute(ctx, "preview", nil)
	if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) || p.took() != "" {
		t.Fatalf("preview saved links: %v", err)
	}
	syncOnce(s)
	p.took()
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	r := s.Execute(ctx, "preview", nil)
	after, err := os.Stat(file)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || p.took() != "" {
		t.Fatalf("preview changed the links: %v", err)
	}
	if row := rowOf(t, r, "m1"); row.Action != "would_download" || !strings.Contains(row.Reason, "removed or is private") || row.NextTry == "" {
		t.Fatalf("row %+v", row)
	}
}

// With re-downloads on, a replacement whose video is gone leaves the current
// theme in place, both when it is tried and when it is skipped.
func TestGoneReplacementKeepsTheme(t *testing.T) {
	s, cfg, p, silo := deadLinkServer(t)
	cfg.Redownload = ptr(true)
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	syncOnce(s)
	dir := silo.item("m2").dir
	files := themeFiles(t, dir)
	p.links["m2"] = "gone2"
	p.fails["gone2"] = goneVideo()
	p.took()
	for _, want := range []string{"gone2", ""} {
		r := syncOnce(s)
		if got := p.took(); got != want || hasAction(r.Rows, "removed") || rowOf(t, r, "m2").Action != "download_failed" {
			t.Fatalf("fetched %q: %+v", got, r.Rows)
		}
		if now := themeFiles(t, dir); len(files) != 1 || !slices.Equal(now, files) {
			t.Fatalf("themes %v, then %v", files, now)
		}
	}
}

func TestSkippedVideoLeavesDownloadLimit(t *testing.T) {
	s, cfg, p, silo := deadLinkServer(t)
	syncOnce(s)
	silo.addMovie("m3", "Movie 3")
	p.links["m3"] = "third"
	cfg.MaxDownloads = 1
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	p.took()
	if r := syncOnce(s); p.took() != "third" || r.Downloaded != 1 || hasAction(r.Rows, "deferred") {
		t.Fatalf("rows %+v", r.Rows)
	}
}

// A run that is stopped keeps what it learned.
func TestCancelledRunSavesGoneVideo(t *testing.T) {
	s, cfg, p, _ := deadLinkServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	p.after = cancel
	if r := s.Execute(ctx, "sync", nil); r.State != "cancelled" || len(savedDays(cfg)) != 1 {
		t.Fatalf("state %s, days %v", r.State, savedDays(cfg))
	}
}

// Whatever the clock did, a link never waits for more than 30 days.
func TestGoneVideoWithWrongClock(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		tried   time.Duration
		days    int
		waiting bool
	}{
		{0, 1, true},
		{time.Hour, 30, false}, // saved in the future
		{400 * 24 * time.Hour, 30, false},
		{-29 * 24 * time.Hour, 30, true},
		{-30 * 24 * time.Hour, 30, false},
		{-30 * 24 * time.Hour, 9999, false},
		{-24 * time.Hour, -5, false},
	} {
		dir := t.TempDir()
		data := fmt.Sprintf(`{"version":1,"links":{%q:{"tried":%d,"days":%d}}}`, deadLinkKey(linkCandidate("gone")), now.Add(tc.tried).Unix(), tc.days)
		if err := os.WriteFile(filepath.Join(dir, deadLinksFile), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		d := openDeadLinks(dir, false)
		d.now = func() time.Time { return now }
		if got := d.skip(linkCandidate("gone")) != ""; got != tc.waiting {
			t.Errorf("tried %v from now, %d days: waiting %v", tc.tried, tc.days, got)
		}
	}
}

func TestDeadLinksStayFew(t *testing.T) {
	dir := t.TempDir()
	d := openDeadLinks(dir, false)
	now := time.Now().Unix()
	for i := range maxDeadLinks + 5 {
		d.links[fmt.Sprintf("%032d", i)] = deadLink{Tried: now - int64(i), Days: 30}
	}
	d.links["old"] = deadLink{Tried: now - 61*24*60*60, Days: 30}
	d.links["future"] = deadLink{Tried: now + 61*24*60*60, Days: 30}
	if err := d.save(); err != nil {
		t.Fatal(err)
	}
	saved := readDeadLinks(dir)
	if _, newest := saved[fmt.Sprintf("%032d", 0)]; len(saved) != maxDeadLinks || !newest || !maps.Equal(saved, d.links) {
		t.Fatalf("%d links saved", len(saved))
	}
	// Even a run that learns nothing drops old links.
	saved["old"] = deadLink{Tried: now - 61*24*60*60, Days: 30}
	d.links = saved
	if err := d.save(); err != nil || d.links["old"] != (deadLink{}) {
		t.Fatal("kept an old link", err)
	}
}

// Damaged files, and those that are not ours to follow, count as empty.
func TestDamagedDeadLinksAreReplaced(t *testing.T) {
	for _, data := range []string{"", "{", `{"version":2,"links":{"a":{"tried":1,"days":1}}}`, `{"version":1}`, `{"version":1,"links":[]}`} {
		s, cfg, p, _ := deadLinkServer(t)
		file := filepath.Join(cfg.StateDir, deadLinksFile)
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if syncOnce(s); p.took() != "gone good" || len(savedDays(cfg)) != 1 {
			t.Fatalf("%q: days %v", data, savedDays(cfg))
		}
	}
	dir, target := t.TempDir(), filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(target, []byte(`{"version":1,"links":{"a":{"tried":1,"days":1}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, deadLinksFile)); err != nil {
		t.Fatal(err)
	}
	if links := readDeadLinks(dir); len(links) != 0 {
		t.Fatalf("followed a symlink: %v", links)
	}
}

// Videos found gone on different days are one line of the summary, and the page
// still shows each date.
func TestGoneVideosShareASummaryLine(t *testing.T) {
	r := Report{At: time.Now()}
	for _, date := range []string{"2026-12-25", "2027-01-08"} {
		r.add(Row{Item: date, Season: -1, Action: "download_failed", Reason: goneReason, NextTry: date})
	}
	r.finish()
	if len(r.Summary) != 1 || r.Summary[0].Count != 2 {
		t.Fatalf("summary: %+v", r.Summary)
	}
	s := New(nil, nil, nil)
	s.report, s.newReport = r, r
	s.newReport.At = r.At.Add(time.Minute) // or the page leaves it out
	page, err := s.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: "/"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range r.Rows {
		if n := strings.Count(string(page.GetBody()), "Next try: "+row.NextTry+" (UTC)"); n != 2 {
			t.Fatalf("%s is shown %d times, want once per table", row.NextTry, n)
		}
	}
}

// Scheduled runs skip the new video, so the preview must not list the current
// theme for removal.
func TestPreviewKeepsThemeWhoseReplacementIsGone(t *testing.T) {
	s, cfg, p, _ := deadLinkServer(t)
	if r := syncOnce(s); r.Downloaded != 1 {
		t.Fatalf("first run: %+v", r)
	}
	p.links["m2"] = "gone"
	cfg.Redownload = ptr(true)
	if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	r := s.Execute(context.Background(), "preview", nil)
	if row := rowOf(t, r, "m2"); row.Action != "would_download" || row.NextTry == "" || hasAction(r.Rows, "would_remove") {
		t.Fatalf("preview: %+v", r.Rows)
	}
}
