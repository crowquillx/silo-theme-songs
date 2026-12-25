package pluginapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/engine"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// releveler is a general or anime provider that can make a theme from a saved
// one. The result is the saved bytes after "new volume of ".
type releveler struct {
	lookupProvider
	t *testing.T
	// from holds the level each call was told, and err fails the calls.
	from []float64
	err  error
	// unready is why CanRelevel refuses.
	unready error
	// onRelevel, if set, runs before the saved theme is read.
	onRelevel func()
	// preflights counts the checks of the tools a download needs.
	preflights   int
	preflightErr error
}

func (p *releveler) CanRelevel(context.Context) error { return p.unready }
func (p *releveler) Relevel(ctx context.Context, from float64, saved func(context.Context, io.Writer) error) (*provider.StagedAudio, error) {
	p.from = append(p.from, from)
	if p.onRelevel != nil {
		p.onRelevel()
	}
	if p.err != nil {
		return nil, p.err
	}
	data := bytes.NewBufferString("new volume of ")
	if err := saved(ctx, data); err != nil {
		return nil, err
	}
	path := filepath.Join(p.t.TempDir(), "theme.mp3")
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		p.t.Fatal(err)
	}
	return &provider.StagedAudio{Path: path, Format: "mp3"}, nil
}
func (p *releveler) Preflight(context.Context, Candidate) error {
	p.preflights++
	return p.preflightErr
}

// volumeTest is a movie whose theme was downloaded for -16 LUFS.
type volumeTest struct {
	*testing.T
	silo  *fakeSilo
	movie *fakeItem
	p     *releveler
	s     *Server
	cfg   Config
}

func newVolumeTest(t *testing.T, first Loudness) *volumeTest {
	t.Helper()
	silo := newFakeSilo(t, "movies")
	v := &volumeTest{T: t, silo: silo, movie: silo.addMovie("movie:1", "Movie"), p: &releveler{t: t}}
	v.p.staged = stagedAudio(t)
	v.s, v.cfg = newTestServer(t, silo, v.p, nil)
	v.cfg.Redownload = ptr(true)
	if r := v.at(first); r.Downloaded != 1 || v.p.calls.Load() != 1 {
		t.Fatalf("first run: %+v", r)
	}
	v.p.preflights, v.p.confirms = 0, 0
	return v
}

// at runs a sync with the given volume.
func (v *volumeTest) at(volume Loudness) Report {
	v.Helper()
	v.cfg.ThemeLoudness = volume
	if err := v.s.ConfigureLocal(context.Background(), v.cfg); err != nil {
		v.Fatal(err)
	}
	return v.s.Execute(context.Background(), "sync", nil)
}

// expect checks how many downloads and local volume changes there were in all,
// and the theme the folder holds now.
func (v *volumeTest) expect(downloads, local int, suffix string, releveled bool) {
	v.Helper()
	files, records := themeFiles(v.T, v.movie.dir), v.s.general.engine.Records()
	if int(v.p.calls.Load()) != downloads || len(v.p.from) != local {
		v.Fatalf("%d downloads and %d local changes, want %d and %d", v.p.calls.Load(), len(v.p.from), downloads, local)
	}
	if len(files) != 1 || !strings.HasSuffix(files[0], suffix) || len(records) != 1 || records[0].Filename != files[0] || records[0].Releveled != releveled {
		v.Fatalf("files %v records %+v, want one %s", files, records, suffix)
	}
}

func (v *volumeTest) theme() string {
	v.Helper()
	return filepath.Join(v.movie.dir, "theme-music", themeFiles(v.T, v.movie.dir)[0])
}

// One volume change per download uses the saved theme, the next one downloads.
func TestVolumeChangeUsesTheSavedThemeOnce(t *testing.T) {
	v := newVolumeTest(t, "-16")
	original, _ := os.ReadFile(v.theme())
	// A download would need these tools; changing the volume does not.
	v.p.preflightErr = errors.New("yt-dlp is missing")
	r := v.at("-20")
	if r.Downloaded != 1 || !hasAction(r.Rows, "downloaded") || !hasAction(r.Rows, "removed") || r.State != "complete" {
		t.Fatalf("volume change: %+v", r)
	}
	v.expect(1, 1, "-lufs20.mp3", true)
	if v.p.from[0] != -16 || v.p.preflights != 0 {
		t.Fatalf("from %v, %d preflights", v.p.from, v.p.preflights)
	}
	if got, _ := os.ReadFile(v.theme()); string(got) != "new volume of "+string(original) {
		t.Fatalf("theme %q", got)
	}
	if r := v.at("-20"); r.Downloaded != 0 {
		t.Fatalf("repeat run: %+v", r)
	}
	v.p.preflightErr = nil
	v.at("-18")
	v.expect(2, 1, "-lufs18.mp3", false)
	v.at("-14")
	v.expect(2, 2, "-lufs14.mp3", true)
}

func TestVolumeChangeWithoutRedownloadChangesNothing(t *testing.T) {
	v := newVolumeTest(t, "-16")
	v.cfg.Redownload = nil
	v.at("-20")
	v.expect(1, 0, "-lufs16.mp3", false)
}

func TestVolumeChangeToOriginalDownloads(t *testing.T) {
	v := newVolumeTest(t, "-16")
	v.at("off")
	v.expect(2, 0, "movie.mp3", false)
}

// "Original" and records from before the volume setting look the same. They
// are used only when the source is an MP3, which was then saved as it is.
func TestVolumeChangeFromOriginal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extension string
		extract   bool
		local     int
	}{{"MP3", "mp3", false, 1}, {"Ogg", "ogg", false, 0}, {"YouTube", "mp3", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			silo := newFakeSilo(t, "movies")
			v := &volumeTest{T: t, silo: silo, movie: silo.addMovie("movie:1", "Movie"), p: &releveler{t: t}}
			v.p.staged = stagedAudio(t)
			v.p.candidates = []Candidate{{ID: "source", Title: "Movie", Extension: tc.extension, Extract: tc.extract}}
			v.s, v.cfg = newTestServer(t, silo, v.p, nil)
			v.cfg.Redownload = ptr(true)
			v.at("off")
			v.at("-16")
			v.expect(2-tc.local, tc.local, "-lufs16.mp3", tc.local == 1)
			if tc.local == 1 && v.p.from[0] != 0 {
				t.Fatalf("from %v", v.p.from)
			}
		})
	}
}

// Whatever keeps the saved theme from being used leads to a download, and a
// replaced link always wins.
func TestVolumeChangeFallsBackToADownload(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(v *volumeTest)
		local int
	}{
		{"conversion failed", func(v *volumeTest) { v.p.err = errors.New("cannot convert") }, 1},
		{"tools missing", func(v *volumeTest) { v.p.unready = errors.New("no FFmpeg") }, 0},
		{"link replaced since it was selected", func(v *volumeTest) {
			v.p.current = &Candidate{ID: "replaced", Title: "Other", Extension: "ogg"}
		}, 0},
		{"another source selected", func(v *volumeTest) {
			v.p.candidates = []Candidate{{ID: "other", Title: "Other", Extension: "ogg"}}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVolumeTest(t, "-16")
			tc.set(v)
			v.at("-20")
			v.expect(2, tc.local, "-lufs20.mp3", false)
			if id := v.s.general.engine.Records()[0].SourceID; v.p.current != nil && id != "replaced" {
				t.Fatalf("saved from %s", id)
			}
		})
	}
}

// An offline source, a paused extractor and a removed video do not matter, but
// a link the service no longer has does.
func TestVolumeChangeWithSourceOffline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		confirm error
		local   bool
	}{
		{"video offline", nil, true},
		{"links offline", &provider.Error{Code: provider.Transient, Op: "themerrdb"}, true},
		{"links timed out", context.DeadlineExceeded, true},
		{"link withdrawn", &provider.Error{Code: provider.Absent, Op: "themerrdb"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVolumeTest(t, "-16")
			v.p.fetchErr, v.p.confirmErr = &provider.Error{Code: provider.UnavailableMedia, Op: "video"}, tc.confirm
			r := v.at("-20")
			if tc.local {
				v.expect(1, 1, "-lufs20.mp3", true)
			} else {
				v.expect(1, 0, "-lufs16.mp3", false)
				if !hasAction(r.Rows, "source_unavailable") {
					t.Fatalf("rows %+v", r.Rows)
				}
			}
		})
	}
}

// A link known to be dead neither stops a volume change nor is forgotten by it.
func TestVolumeChangeLeavesDeadLinksAlone(t *testing.T) {
	v := newVolumeTest(t, "-16")
	key := deadLinkKey(Candidate{})
	links := map[string]deadLink{key: {Tried: time.Now().Unix(), Days: 3}}
	data, _ := json.Marshal(map[string]any{"version": 1, "links": links})
	path := filepath.Join(v.cfg.StateDir, deadLinksFile)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if len(readDeadLinks(v.cfg.StateDir)) != 1 {
		t.Fatalf("fixture not read: %s", data)
	}
	v.at("-20")
	v.expect(1, 1, "-lufs20.mp3", true)
	if got := readDeadLinks(v.cfg.StateDir); len(got) != 1 || got[key] != links[key] {
		t.Fatalf("dead links %+v", got)
	}
}

func TestVolumeChangeInDryRunAndPastTheLimit(t *testing.T) {
	v := newVolumeTest(t, "-16")
	other := v.silo.addMovie("movie:2", "Other")
	v.at("-16")
	v.p.preflights = 0
	v.cfg.DryRun = ptr(true)
	r := v.at("-20")
	if !hasAction(r.Rows, "would_download") || !hasAction(r.Rows, "would_remove") || len(v.p.from) != 0 || v.p.preflights != 0 {
		t.Fatalf("dry run: %+v", r.Rows)
	}
	v.cfg.DryRun, v.cfg.MaxDownloads = nil, 1
	r = v.at("-20")
	if r.Downloaded != 1 || !hasAction(r.Rows, "deferred") || len(v.p.from) != 1 || v.p.preflights != 0 {
		t.Fatalf("limited run: %+v", r)
	}
	v.at("-20")
	if files := themeFiles(t, other.dir); len(v.p.from) != 2 || v.p.calls.Load() != 2 || len(files) != 1 || !strings.HasSuffix(files[0], "-lufs20.mp3") {
		t.Fatalf("next run: %v, %d local", files, len(v.p.from))
	}
}

// A theme someone edited is neither used nor replaced, also when that happens
// during the run, after its files were checked.
func TestVolumeChangeKeepsAnEditedTheme(t *testing.T) {
	for _, during := range []bool{false, true} {
		v := newVolumeTest(t, "-16")
		theme := v.theme()
		edit := func() {
			data, _ := os.ReadFile(theme)
			if err := os.WriteFile(theme, bytes.ToUpper(data), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if during {
			v.p.onRelevel = edit
		} else {
			edit()
		}
		edited, _ := os.ReadFile(theme)
		edited = bytes.ToUpper(edited)
		r := v.at("-20")
		if got, _ := os.ReadFile(theme); r.Downloaded != 0 || !bytes.Equal(got, edited) || len(themeFiles(t, v.movie.dir)) != 1 {
			t.Fatalf("during=%v: theme %q, report %+v", during, got, r)
		}
		if rec := v.s.general.engine.Records(); len(rec) != 1 || rec[0].Status != engine.Protected {
			t.Fatalf("during=%v: records %+v", during, rec)
		}
	}
}

// The folder is read again before the work, since the run's scan can be old.
func TestVolumeChangeReadsTheFolderAgain(t *testing.T) {
	for _, tc := range []struct {
		name, file, action string
	}{
		{"a theme of its own", "theme.mp3", "preserved"},
		{"an unknown video", "other.mkv", "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVolumeTest(t, "-16")
			v.p.onSelect = func(Target) {
				if err := os.WriteFile(filepath.Join(v.movie.dir, tc.file), []byte("x"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			r := v.at("-20")
			if !hasAction(r.Rows, tc.action) || len(r.Rows) != 1 {
				t.Fatalf("rows %+v", r.Rows)
			}
			v.expect(1, 0, "-lufs16.mp3", false)
			if v.p.confirms != 0 {
				t.Fatal("link confirmed for a folder that cannot take the theme")
			}
		})
	}
}

// Publishing proves the folder once more, since it can change meanwhile.
func TestVolumeChangeProvesTheFolderBeforePublishing(t *testing.T) {
	v := newVolumeTest(t, "-16")
	v.p.onRelevel = func() {
		if err := os.WriteFile(filepath.Join(v.movie.dir, "other.mkv"), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if r := v.at("-20"); !hasAction(r.Rows, "refused") || r.Downloaded != 0 {
		t.Fatalf("rows %+v", r.Rows)
	}
	v.expect(1, 1, "-lufs16.mp3", false)
}

// The old theme stays through an interruption, and the next run goes on.
func TestInterruptedVolumeChange(t *testing.T) {
	t.Run("before it was saved", func(t *testing.T) {
		v := newVolumeTest(t, "-16")
		ctx, cancel := context.WithCancel(context.Background())
		v.cfg.ThemeLoudness = "-20"
		if err := v.s.ConfigureLocal(ctx, v.cfg); err != nil {
			t.Fatal(err)
		}
		v.p.onRelevel = cancel
		v.p.fetchErr = context.Canceled
		v.s.Execute(ctx, "sync", nil)
		if files := themeFiles(t, v.movie.dir); len(files) != 1 || !strings.HasSuffix(files[0], "-lufs16.mp3") {
			t.Fatalf("files %v", files)
		}
		calls := int(v.p.calls.Load())
		v.p.onRelevel, v.p.fetchErr = nil, nil
		v.at("-20")
		v.expect(calls, 2, "-lufs20.mp3", true)
	})
	for _, written := range []bool{false, true} {
		t.Run(map[bool]string{false: "before the file was written", true: "before the file was recorded"}[written], func(t *testing.T) {
			v := newVolumeTest(t, "-16")
			old := v.s.general.engine.Records()[0]
			path := v.theme()
			content, _ := os.ReadFile(path)
			v.at("-20")
			replacement := v.theme()
			if err := v.s.Close(); err != nil {
				t.Fatal(err)
			}
			// Go back to the moment both themes were on record.
			if err := os.WriteFile(path, content, 0644); err != nil {
				t.Fatal(err)
			}
			if !written {
				os.Remove(replacement)
			}
			statePath := filepath.Join(v.cfg.StateDir, "state.json")
			data, _ := os.ReadFile(statePath)
			var state map[string]any
			json.Unmarshal(data, &state)
			state["records"].([]any)[0].(map[string]any)["status"] = "pending"
			state["records"] = append([]any{old}, state["records"].([]any)...)
			data, _ = json.Marshal(state)
			if err := os.WriteFile(statePath, data, 0600); err != nil {
				t.Fatal(err)
			}
			v.at("-20")
			local := 2
			if written {
				local = 1
			}
			v.expect(1, local, "-lufs20.mp3", true)
		})
	}
}

// A folder takes its next theme only once Silo lists the one before, so no work
// is done for it earlier.
func TestVolumeChangeWaitsForSilo(t *testing.T) {
	silo := newFakeSilo(t, "series")
	silo.addSeries("series:1", "Show", "100")
	anime := &releveler{t: t}
	anime.claims = map[string]bool{"series:1": true}
	anime.candidates = []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}, {ID: "ed1", Title: "ED1", Extension: "ogg"}}
	anime.staged = stagedAudio(t)
	s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
	cfg.Redownload = ptr(true)
	for _, volume := range []Loudness{"-16", "-20"} {
		cfg.ThemeLoudness = volume
		if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if volume == "-20" {
			silo.mu.Lock()
			silo.scanDiscovers, silo.visible = false, map[string]bool{}
			silo.mu.Unlock()
		}
		r := s.Execute(context.Background(), "sync", nil)
		if volume == "-20" && (r.Downloaded != 1 || len(anime.from) != 1 || !hasAction(r.Rows, "destination_unconfirmed") || hasAction(r.Rows, "removed")) {
			t.Fatalf("%d local, %+v", len(anime.from), r)
		}
	}
}

// Every selected anime theme of a folder is changed before an old one goes.
func TestVolumeChangeOfAnimeThemes(t *testing.T) {
	silo := newFakeSilo(t, "series")
	silo.addSeries("series:1", "Show", "100")
	anime := &releveler{t: t}
	anime.claims = map[string]bool{"series:1": true}
	anime.candidates = []Candidate{{ID: "op1", Title: "OP1", Extension: "ogg"}, {ID: "ed1", Title: "ED1", Extension: "ogg"}}
	anime.staged = stagedAudio(t)
	s, cfg := newTestServer(t, silo, &fakeProvider{}, anime)
	cfg.Redownload = ptr(true)
	season := filepath.Join(silo.root, "Show", "Season 01")
	run := func(volume Loudness) Report {
		cfg.ThemeLoudness = volume
		if err := s.ConfigureLocal(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		return s.Execute(context.Background(), "sync", nil)
	}
	run("-16")
	anime.onRelevel = func() {
		old := 0
		for _, f := range themeFiles(t, season) {
			if strings.HasSuffix(f, "-lufs16.mp3") {
				old++
			}
		}
		if old != 2 {
			t.Errorf("%d old themes during the change", old)
		}
	}
	if r := run("-20"); r.Downloaded != 2 || anime.calls.Load() != 2 || len(anime.from) != 2 {
		t.Fatalf("%d downloads, %d local, %+v", anime.calls.Load(), len(anime.from), r)
	}
	files := themeFiles(t, season)
	if len(files) != 2 || !strings.HasSuffix(files[0], "-lufs20.mp3") || !strings.HasSuffix(files[1], "-lufs20.mp3") {
		t.Fatalf("files %v", files)
	}
}
