// Package anime adapts anime mapping and AnimeThemes metadata to pluginapp.Provider.
package anime

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crowquillx/silo-theme-songs/internal/animethemes"
	"github.com/crowquillx/silo-theme-songs/internal/mapping"
	"github.com/crowquillx/silo-theme-songs/pkg/pluginapp"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// ProviderConfig is the JSON value in pluginapp.Config.AnimeProvider. ManualMappings
// keys are "tvdb_show:<id>:s<season>" or "tmdb_show:<id>:s<season>".
// SeriesFallback keys are Silo series IDs and apply only to series targets.
// MappingUpdateHours applies to every mapping source; 0 means 24.
type ProviderConfig struct {
	AnimapURL          string              `json:"animap_url"`
	AniBridgeURL       string              `json:"anibridge_url"`
	AnimeListsURL      string              `json:"anime_lists_url"`
	MappingUpdateHours int                 `json:"mapping_update_hours"`
	OP                 *bool               `json:"op"`
	ED                 *bool               `json:"ed"`
	AllDistinct        bool                `json:"all_distinct"`
	AllowSpoiler       bool                `json:"allow_spoiler"`
	AllowNSFW          bool                `json:"allow_nsfw"`
	AllowOverlap       bool                `json:"allow_overlap"`
	ManualMappings     map[string][]string `json:"manual_mappings"`
	SeriesFallback     map[string][]string `json:"series_fallback"`
	SelectionOverrides map[string][]string `json:"selection_overrides"`
	AudioHosts         []string            `json:"audio_hosts"`
	FFmpeg             string              `json:"ffmpeg"`
}
type Adapter struct {
	config      ProviderConfig
	stateDir    string
	mapping     *mapping.Store
	themes      *animethemes.Client
	downloader  *provider.Downloader
	mu          sync.Mutex
	lastRefresh time.Time
	// sources are the mapping sources in the order they answer.
	sources []*source
}

// source is one mapping source. Its last good copy and that copy's state are
// saved in the state directory.
type source struct {
	name, file, metaFile, url string
	// parse installs a copy and returns when it was built, if it says so.
	parse  func(data []byte, tag string) (time.Time, error)
	update func(ctx context.Context, url string, held mapping.Meta) (mapping.Meta, []byte, error)
	meta   mapping.Meta
	// opened is set once the saved copy was read, loaded once a copy is
	// installed.
	opened, loaded bool
	// unsaved is a new copy, and unsavedMeta a new state, not yet on disk.
	unsaved     []byte
	unsavedMeta bool
	saveError   error
}

func newSources(m *mapping.Store, cfg ProviderConfig) []*source {
	return []*source{
		{name: mapping.AnimapName, file: "animap.json", metaFile: "animap-meta.json", url: cmp.Or(cfg.AnimapURL, mapping.DefaultAnimapURL), update: m.UpdateAnimap,
			parse: func(data []byte, tag string) (time.Time, error) {
				x, e := m.LoadAnimap(data, tag)
				if e != nil {
					return time.Time{}, e
				}
				return x.GeneratedAt, nil
			}},
		{name: "anibridge", file: "anibridge-v3.json", metaFile: "anibridge-meta.json", url: cmp.Or(cfg.AniBridgeURL, mapping.DefaultAniBridgeURL), update: m.UpdateAniBridge,
			parse: func(data []byte, _ string) (time.Time, error) { _, e := m.LoadAniBridge(data); return time.Time{}, e }},
		{name: "anime-lists", file: "anime-lists.xml", metaFile: "anime-lists-meta.json", url: cmp.Or(cfg.AnimeListsURL, mapping.DefaultAnimeListsURL), update: m.UpdateAnimeLists,
			parse: func(data []byte, _ string) (time.Time, error) { _, e := m.LoadAnimeLists(data); return time.Time{}, e }},
	}
}

// New is the pluginapp.Factory for this binary. The parent supplies persistent
// stateDir and validates destination ownership before publishing staged audio.
func New(c pluginapp.Config) (pluginapp.Provider, error) {
	cfg := ProviderConfig{FFmpeg: provider.BundledTool("ffmpeg")}
	if len(c.AnimeProvider) > 0 {
		if e := json.Unmarshal(c.AnimeProvider, &cfg); e != nil {
			return nil, fmt.Errorf("anime provider config: %w", e)
		}
	}
	// The settings form's switches override the provider JSON.
	if c.AnimeOpenings != nil {
		cfg.OP = c.AnimeOpenings
	}
	if c.AnimeEndings != nil {
		cfg.ED = c.AnimeEndings
	}
	if c.AnimeSpoilers != nil {
		cfg.AllowSpoiler = *c.AnimeSpoilers
	}
	if c.AnimeNSFW != nil {
		cfg.AllowNSFW = *c.AnimeNSFW
	}
	if !filepath.IsAbs(c.StateDir) || c.StateDir == "/" {
		return nil, errors.New("anime provider requires absolute state_dir")
	}
	if cfg.MappingUpdateHours < 0 || cfg.MappingUpdateHours > 24*30 {
		return nil, errors.New("mapping_update_hours out of range")
	}
	if len(cfg.AudioHosts) == 0 {
		cfg.AudioHosts = []string{"a.animethemes.moe"}
	}
	for _, h := range cfg.AudioHosts {
		if h == "" || strings.ContainsAny(h, "/:@ ") {
			return nil, errors.New("invalid audio host")
		}
	}
	if e := os.MkdirAll(c.StateDir, 0700); e != nil {
		return nil, e
	}
	m := mapping.NewStore(nil)
	sources := newSources(m, cfg)
	for _, v := range sources {
		v.readMeta(c.StateDir)
	}
	return &Adapter{config: cfg, stateDir: c.StateDir, mapping: m, sources: sources, themes: animethemes.NewClient(nil), downloader: &provider.Downloader{Tools: provider.ToolPaths{FFprobe: provider.DefaultTool(c.FFprobe, "ffprobe"), FFmpeg: provider.DefaultTool(cfg.FFmpeg, "ffmpeg")}, StageParent: c.StateDir, AllowedDirectHosts: cfg.AudioHosts, Loudness: c.LoudnessTarget()}}, nil
}
func readCached(path string) ([]byte, error) {
	info, e := os.Stat(path)
	if e != nil {
		return nil, e
	}
	if info.Size() > mapping.MaxSnapshotBytes {
		return nil, errors.New("cached mapping exceeds size limit")
	}
	return os.ReadFile(path)
}
func fileHash(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// readMeta reads the state of the saved copy. The copy itself is read and
// parsed when a run first needs mappings, not at every start.
func (s *source) readMeta(dir string) {
	if raw, e := readCached(filepath.Join(dir, s.metaFile)); e != nil || json.Unmarshal(raw, &s.meta) != nil {
		s.meta = mapping.Meta{}
	}
	if _, e := os.Stat(filepath.Join(dir, s.file)); e != nil {
		s.meta = mapping.Meta{Error: s.meta.Error, ErrorAt: s.meta.ErrorAt}
	}
}

// open returns the saved copy the first time it is called, and nil after that
// or when there is none.
func (s *source) open(dir string) []byte {
	if s.opened {
		return nil
	}
	s.opened = true
	data, e := readCached(filepath.Join(dir, s.file))
	if os.IsNotExist(e) {
		s.meta = mapping.Meta{Error: s.meta.Error, ErrorAt: s.meta.ErrorAt}
		return nil
	}
	if e != nil {
		s.drop(e)
		return nil
	}
	if sum := fileHash(data); sum != s.meta.SHA256 {
		// The state does not describe this copy; check again.
		s.meta = mapping.Meta{SHA256: sum}
	}
	return data
}

// install parses the saved copy unless a copy is already in use, and reports
// whether one is. It reads the copy again when saved is nil, and uses only the
// bytes the state describes.
func (s *source) install(dir string, saved []byte) bool {
	if s.loaded || s.meta.SHA256 == "" {
		return s.loaded
	}
	var e error
	if saved == nil {
		if saved, e = readCached(filepath.Join(dir, s.file)); e == nil && fileHash(saved) != s.meta.SHA256 {
			e = errors.New("the file changed")
		}
	}
	var built time.Time
	if e == nil {
		built, e = s.parse(saved, s.meta.Tag)
	}
	if e != nil {
		s.drop(e)
		return false
	}
	s.meta.GeneratedAt, s.loaded = built, true
	return true
}

// drop forgets an unreadable saved copy. That is not fatal: the next check
// downloads it again, and the other sources answer until then.
func (s *source) drop(e error) {
	s.meta = mapping.Meta{Error: "saved " + s.name + " copy unreadable: " + e.Error(), ErrorAt: time.Now().UTC()}
}
func enabled(v *bool) bool { return v == nil || *v }
func (a *Adapter) refresh(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	interval := time.Duration(a.config.MappingUpdateHours) * time.Hour
	if interval == 0 {
		interval = 24 * time.Hour
	}
	// A time read from disk is in the future once the clock was set back.
	if since := time.Since(a.lastRefresh); !a.lastRefresh.IsZero() && since >= 0 && since < interval {
		return nil
	}
	// Each source updates separately. A failed fetch never replaces its last
	// valid in-memory snapshot or its cached source bytes.
	var failures, cacheFailures []error
	next := time.Now()
	for _, v := range a.sources {
		before := v.meta
		if e := a.refreshSource(ctx, v, interval); e != nil {
			failures = append(failures, fmt.Errorf("%s: %w", v.name, e))
		} else if v.meta.CheckedAt.Before(next) {
			// Checked before a restart, so it is due sooner than the others.
			next = v.meta.CheckedAt
		}
		v.unsavedMeta = v.unsavedMeta || v.meta != before
		v.saveError = v.save(a.stateDir)
		if v.saveError != nil && (v.name != mapping.AnimapName || v.unsaved == nil) {
			cacheFailures = append(cacheFailures, v.saveError)
		}
		if e := ctx.Err(); e != nil {
			return e // the next run checks what is still due
		}
	}
	if len(cacheFailures) > 0 {
		return errors.Join(cacheFailures...)
	}
	if !a.mapping.HasSnapshots() {
		return errors.Join(failures...)
	}
	a.lastRefresh = next
	return nil
}

// refreshSource puts the current copy of a source in use. It checks for a new
// one at most once per interval, across restarts: the check time is saved with
// the copy. A failure keeps the held copy.
func (a *Adapter) refreshSource(ctx context.Context, s *source, interval time.Duration) error {
	saved := s.open(a.stateDir)
	now := time.Now()
	if s.meta.URL == s.url && !s.meta.CheckedAt.After(now) && now.Sub(s.meta.CheckedAt) < interval && s.install(a.stateDir, saved) {
		return nil
	}
	// The saved copy is parsed only once it is known to stay in use, and not
	// held in memory during the download.
	saved = nil
	meta, data, e := s.update(ctx, s.url, s.meta)
	if e == nil && data == nil {
		if s.install(a.stateDir, nil) {
			meta.GeneratedAt = s.meta.GeneratedAt
		} else {
			// The saved copy is the current one but unreadable, and is now
			// dropped, so this downloads it.
			meta, data, e = s.update(ctx, s.url, s.meta)
		}
	}
	if e != nil && ctx.Err() != nil {
		return ctx.Err() // a cancelled run says nothing about the source
	}
	if e != nil {
		s.install(a.stateDir, nil)
		s.meta.Error, s.meta.ErrorAt = e.Error(), now.UTC()
		return e
	}
	if data != nil {
		s.unsaved = data
	}
	s.meta, s.loaded = meta, true
	return nil
}

// save writes what is not on disk yet. After a failure the copy stays in use
// and the next refresh writes it again, without another download. The state
// goes last, so it never describes a copy that was not saved.
func (s *source) save(dir string) error {
	if s.unsaved != nil {
		if e := saveSnapshot(dir, s.file, s.unsaved); e != nil {
			return fmt.Errorf("%s cache: %w", s.file, e)
		}
		s.unsaved = nil
	}
	if s.unsavedMeta {
		data, e := json.MarshalIndent(s.meta, "", "  ")
		if e == nil {
			e = saveSnapshot(dir, s.metaFile, append(data, '\n'))
		}
		if e != nil {
			return fmt.Errorf("%s: %w", s.metaFile, e)
		}
		s.unsavedMeta = false
	}
	return nil
}

// Status describes the anime mapping data for the Theme Songs page.
func (a *Adapter) Status() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	var out []string
	x := a.sources[0].meta
	if e := a.sources[0].saveError; e != nil && x.Error == "" {
		x.Error, x.ErrorAt = e.Error(), now
	}
	switch {
	case x.SHA256 != "" && !x.GeneratedAt.IsZero():
		built := x.GeneratedAt.Format(time.DateOnly)
		version := cmp.Or(x.Tag, "built "+built)
		line := fmt.Sprintf("Anime mappings: animap %s, built %s (%s), checked %s; AniBridge and Anime-Lists are fallbacks.", version, built, age(now, x.GeneratedAt), age(now, x.CheckedAt))
		if x.Error != "" {
			line = fmt.Sprintf("Anime mappings: animap update failed %s (%s); still using animap %s, built %s (%s). AniBridge and Anime-Lists are fallbacks.", age(now, x.ErrorAt), x.Error, version, built, age(now, x.GeneratedAt))
		}
		out = append(out, line)
	case x.Error != "":
		out = append(out, fmt.Sprintf("Anime mappings: animap unavailable (%s, %s); AniBridge and Anime-Lists answer alone.", x.Error, age(now, x.ErrorAt)))
	}
	for _, v := range a.sources[1:] {
		switch {
		case v.meta.Error == "":
		case v.meta.SHA256 == "":
			out = append(out, fmt.Sprintf("Anime mappings: %s unavailable (%s).", v.name, v.meta.Error))
		default:
			out = append(out, fmt.Sprintf("Anime mappings: %s update failed (%s); the last good copy stays in use.", v.name, v.meta.Error))
		}
	}
	return out
}
func age(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := now.Sub(t)
	switch {
	case d < time.Hour:
		return "less than an hour ago"
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}
func saveSnapshot(dir, name string, data []byte) error {
	f, e := os.CreateTemp(dir, ".mapping-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if e = f.Chmod(0600); e != nil {
		f.Close()
		return e
	}
	if _, e = f.Write(data); e != nil {
		f.Close()
		return e
	}
	if e = f.Sync(); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	if e = os.Rename(f.Name(), filepath.Join(dir, name)); e != nil {
		return e
	}
	d, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func targetKey(t pluginapp.Target) string {
	if t.Season == nil {
		return "series:" + t.Item.ID
	}
	return fmt.Sprintf("%s:s%d", t.Item.ID, t.Season.Number)
}
func mapKey(provider, id string, season int) string {
	return fmt.Sprintf("%s:%s:s%d", provider, id, season)
}

// aniDBMarker is the AniDB anime ID the Shoko VFS plugin puts in each file
// name, as in "Show - S01E01 [Shoko Series=7] [AniDB Anime=1001] ...mkv".
var aniDBMarker = regexp.MustCompile(`\[AniDB Anime=([1-9][0-9]*)\]`)

// fileMatch reads a season's AniDB anime from its file names. It is exact, so
// it needs no mapping data and comes before any mapping lookup. Season zero is
// left out: its specials can come from several anime and have no themes of
// their own.
func fileMatch(t pluginapp.Target) (mapping.Result, bool) {
	if t.Season == nil || t.Season.Number < 1 {
		return mapping.Result{}, false
	}
	var ids []string
	for _, p := range t.Paths {
		for _, m := range aniDBMarker.FindAllStringSubmatch(filepath.Base(p), -1) {
			if !slices.Contains(ids, m[1]) {
				ids = append(ids, m[1])
			}
		}
	}
	switch len(ids) {
	case 0:
		return mapping.Result{}, false
	case 1:
		return mapping.Result{
			Status:     mapping.Resolved,
			Matches:    []mapping.Match{{AniDBID: ids[0], Source: "filename", CoverageUnknown: true}},
			Provenance: mapping.Source{Name: "filename", Version: "filename"},
		}, true
	}
	return mapping.Result{Status: mapping.Ambiguous, Reason: "season files name several AniDB anime: " + strings.Join(ids, ", ")}, true
}

func (a *Adapter) resolve(t pluginapp.Target) (mapping.Result, error) {
	if t.Season == nil {
		ids := a.config.SeriesFallback[t.Item.ID]
		if len(ids) == 0 {
			return mapping.Result{Status: mapping.Missing}, nil
		}
		matches := make([]mapping.Match, 0, len(ids))
		for _, id := range ids {
			if n, e := strconv.Atoi(id); e != nil || n <= 0 {
				return mapping.Result{}, errors.New("invalid series fallback AniDB ID")
			}
			matches = append(matches, mapping.Match{AniDBID: id, Source: "manual", CoverageUnknown: true})
		}
		return mapping.Result{Status: mapping.Resolved, Matches: matches, Provenance: mapping.Source{Name: "manual", Version: "manual"}}, nil
	}
	if mapped, ok := fileMatch(t); ok {
		return mapped, nil
	}
	r := a.mapping.Resolver()
	n := t.Season.Number
	// Explicit mappings take precedence regardless of the configured provider.
	for _, p := range []struct{ kind, id string }{{"tvdb_show", t.Item.TVDB}, {"tmdb_show", t.Item.TMDB}} {
		if p.id == "" {
			continue
		}
		key := mapKey(p.kind, p.id, n)
		if ids, ok := a.config.ManualMappings[key]; ok {
			if len(ids) == 0 {
				return mapping.Result{Status: mapping.Missing, Reason: "manual mapping disabled"}, nil
			}
			got := r.Resolve(mapping.Query{Provider: p.kind, ID: p.id, Season: n, ManualAniDBIDs: ids})
			if got.Status == mapping.Missing {
				return mapping.Result{}, fmt.Errorf("manual mapping %s: %s", key, got.Reason)
			}
			return got, nil
		}
	}
	results := []mapping.Result{}
	for _, p := range []struct{ kind, id string }{{"tvdb_show", t.Item.TVDB}, {"tmdb_show", t.Item.TMDB}} {
		if p.id == "" {
			continue
		}
		// Season themes include every mapped cour. Target.Episodes can describe
		// only the media currently present and must not narrow the season set.
		got := r.Resolve(mapping.Query{Provider: p.kind, ID: p.id, Season: n})
		if got.Status != mapping.Missing {
			results = append(results, got)
		}
	}
	if len(results) == 0 {
		return mapping.Result{Status: mapping.Missing}, nil
	}
	// animap (TVDB only) wins, then AniBridge, then Anime-Lists. TVDB and
	// TMDB answers from the same source must agree.
	slices.SortStableFunc(results, func(x, y mapping.Result) int { return rank(x) - rank(y) })
	best := results[0]
	if best.Status == mapping.Ambiguous {
		return best, nil
	}
	for _, other := range results[1:] {
		if other.Provenance.Name != best.Provenance.Name {
			continue
		}
		if other.Status == mapping.Ambiguous {
			return other, nil
		}
		if !sameIDs(best.Matches, other.Matches) {
			return mapping.Result{Status: mapping.Ambiguous, Reason: "TVDB and TMDB mappings disagree"}, nil
		}
	}
	return best, nil
}
func rank(r mapping.Result) int {
	return slices.Index([]string{mapping.AnimapName, "anibridge", "anime-lists"}, r.Provenance.Name)
}

// sameIDs reports whether two answers name the same anime, each with regular or
// special episodes in both. One answer may know both kinds and the other one.
func sameIDs(a, b []mapping.Match) bool {
	within := func(a, b []mapping.Match) bool {
		for _, x := range a {
			if !slices.ContainsFunc(b, func(y mapping.Match) bool {
				return x.AniDBID == y.AniDBID && slices.ContainsFunc(a, func(z mapping.Match) bool {
					return z.AniDBID == y.AniDBID && z.Scope == y.Scope
				})
			}) {
				return false
			}
		}
		return true
	}
	return within(a, b) && within(b, a)
}

// Claims reports whether AnimeThemes handles a series: whether it has a
// manual series fallback or maps any of its seasons, even ambiguously.
func (a *Adapter) Claims(ctx context.Context, targets []pluginapp.Target) (bool, error) {
	for _, t := range targets {
		if t.Season == nil && len(a.config.SeriesFallback[t.Item.ID]) > 0 {
			return true, nil
		}
		// File names identify the anime without the mapping data, so a Shoko
		// library is claimed even while the mapping download is unavailable.
		if mapped, ok := fileMatch(t); ok && mapped.Status != mapping.Missing {
			return true, nil
		}
	}
	if e := a.refresh(ctx); e != nil {
		return false, e
	}
	for _, t := range targets {
		if t.Season == nil {
			continue
		}
		// An invalid manual mapping still claims the series, so that Select
		// reports it for its season and the others get their themes.
		if mapped, e := a.resolve(t); e != nil || mapped.Status != mapping.Missing {
			return true, nil
		}
	}
	return false, nil
}

// Plan lets the AnimeThemes client answer several of the coming targets with
// one request. Each target is resolved only when a request has room for it,
// with the mapping data in use at that time.
func (a *Adapter) Plan(targets []pluginapp.Target) {
	a.themes.ReadAhead(func() []int {
		for len(targets) > 0 {
			t := targets[0]
			if _, ok := fileMatch(t); !ok && t.Season != nil && !a.refreshed() {
				// Claims or Select updates the mapping data first.
				return nil
			}
			targets = targets[1:]
			// Select reports the targets that do not resolve.
			mapped, e := a.resolve(t)
			if e != nil || mapped.Status != mapping.Resolved {
				continue
			}
			if ids, e := aniDBIDs(mapped); e == nil && len(ids) > 0 {
				return ids
			}
		}
		return nil
	})
}

func (a *Adapter) refreshed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.lastRefresh.IsZero()
}

func aniDBIDs(mapped mapping.Result) ([]int, error) {
	ids := make([]int, 0, len(mapped.Matches))
	for _, m := range mapped.Matches {
		id, e := strconv.Atoi(m.AniDBID)
		if e != nil {
			return nil, e
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (a *Adapter) Select(ctx context.Context, t pluginapp.Target) ([]pluginapp.Candidate, error) {
	if t.Season == nil && len(a.config.SeriesFallback[t.Item.ID]) == 0 {
		return nil, nil
	}
	mapped, fromFiles := fileMatch(t)
	if !fromFiles {
		if e := a.refresh(ctx); e != nil {
			return nil, e
		}
		var e error
		if mapped, e = a.resolve(t); e != nil {
			return nil, e
		}
	}
	if mapped.Status == mapping.Ambiguous {
		return nil, fmt.Errorf("anime mapping ambiguous: %s", mapped.Reason)
	}
	if mapped.Status != mapping.Resolved {
		return nil, nil
	}
	ids, e := aniDBIDs(mapped)
	if e != nil {
		return nil, e
	}
	found, e := a.themes.LookupAniDB(ctx, ids)
	if e != nil {
		return nil, e
	}
	all := []animethemes.Anime{}
	// An anime can list several AniDB IDs; the mapped one is its provenance.
	mappedID := map[int]int{}
	for _, id := range ids {
		for _, v := range found[id] {
			if _, ok := mappedID[v.ID]; !ok {
				mappedID[v.ID] = id
			}
			all = append(all, v)
		}
	}
	override := a.config.SelectionOverrides[targetKey(t)]
	opts := animethemes.Options{OP: enabled(a.config.OP), ED: enabled(a.config.ED), AllDistinct: a.config.AllDistinct || len(override) > 0, AllowSpoiler: a.config.AllowSpoiler, AllowNSFW: a.config.AllowNSFW, AllowOverlap: a.config.AllowOverlap}
	selected := animethemes.Select(all, opts)
	allowed := map[string]bool{}
	for _, id := range override {
		allowed[id] = true
	}
	out := make([]pluginapp.Candidate, 0, len(selected))
	provenanceByID := map[int]string{}
	for _, m := range mapped.Matches {
		n, _ := strconv.Atoi(m.AniDBID)
		provenanceByID[n] = m.Source
	}
	for _, c := range selected {
		id := fmt.Sprintf("animethemes-%d-%d", c.ThemeID, c.AudioID)
		if len(override) > 0 && !allowed[id] {
			continue
		}
		title := c.Title
		if title == "" {
			title = fmt.Sprintf("%s%d", c.Type, c.Sequence)
		}
		anidb := mappedID[c.AnimeID]
		out = append(out, pluginapp.Candidate{ID: id, Title: title, URL: c.URL, Extension: c.Extension, Provenance: fmt.Sprintf("%s:%s;anidb:%d;anime:%d", provenanceByID[anidb], mapped.Provenance.SHA256, anidb, c.AnimeID)})
	}
	if len(override) > 0 {
		found := map[string]bool{}
		for _, c := range out {
			found[c.ID] = true
		}
		for _, id := range override {
			if !found[id] {
				return nil, fmt.Errorf("selection override %q unavailable or blocked by safety filters", id)
			}
		}
	}
	return out, nil
}
func (a *Adapter) Fetch(ctx context.Context, c pluginapp.Candidate) (*provider.StagedAudio, error) {
	if c.Extract {
		return nil, errors.New("AnimeThemes audio cannot require extraction")
	}
	return a.downloader.Fetch(ctx, provider.Source{URL: c.URL, Origin: "override", Format: c.Extension})
}

// Preflight lets the runtime refuse download readiness before Fetch when the
// configured probing or conversion tools are missing or unsupported.

func (a *Adapter) Preflight(ctx context.Context, c pluginapp.Candidate) error {
	source, err := (&provider.Resolver{AllowedDirectHosts: a.downloader.AllowedDirectHosts}).Resolve(ctx, provider.Request{Kind: provider.TV, OverrideURL: c.URL})
	if err != nil {
		return err
	}
	if source.Extract || source.Format != c.Extension || c.Extract {
		return &provider.Error{Code: provider.UnsafeURL, Op: "anime audio"}
	}
	_, err = a.downloader.Preflight(ctx, source)
	return err
}

var _ pluginapp.Factory = New
var _ pluginapp.Provider = (*Adapter)(nil)
var _ pluginapp.Claimer = (*Adapter)(nil)
var _ pluginapp.Planner = (*Adapter)(nil)
