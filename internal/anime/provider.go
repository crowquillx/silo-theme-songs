// Package anime adapts anime mapping and AnimeThemes metadata to pluginapp.Provider.
package anime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	// animap is the held animap copy's state, saved as animapMetaFile.
	animap mapping.AnimapMeta
	// failed holds each fallback source's last update error.
	failed map[string]string
}

// animap's copy and its state live beside the other mapping caches.
const (
	animapFile     = "animap.json"
	animapMetaFile = "animap-meta.json"
)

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
	meta := loadAnimap(m, c.StateDir)
	for _, v := range []struct {
		name string
		load func([]byte) (mapping.Source, error)
	}{{"anibridge-v3.json", m.LoadAniBridge}, {"anime-lists.xml", m.LoadAnimeLists}} {
		data, e := readCached(filepath.Join(c.StateDir, v.name))
		if e == nil {
			if _, e = v.load(data); e != nil {
				return nil, fmt.Errorf("cached %s: %w", v.name, e)
			}
		} else if !os.IsNotExist(e) {
			return nil, e
		}
	}
	return &Adapter{config: cfg, stateDir: c.StateDir, mapping: m, animap: meta, failed: map[string]string{}, themes: animethemes.NewClient(nil), downloader: &provider.Downloader{Tools: provider.ToolPaths{FFprobe: provider.DefaultTool(c.FFprobe, "ffprobe"), FFmpeg: provider.DefaultTool(cfg.FFmpeg, "ffmpeg")}, StageParent: c.StateDir, AllowedDirectHosts: cfg.AudioHosts, Loudness: c.LoudnessTarget()}}, nil
}
func readCached(path string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	data, e := io.ReadAll(io.LimitReader(f, mapping.MaxSnapshotBytes+1))
	if e != nil {
		return nil, e
	}
	if len(data) > mapping.MaxSnapshotBytes {
		return nil, errors.New("cached mapping exceeds size limit")
	}
	return data, nil
}

// loadAnimap installs the saved animap copy. An unreadable copy is dropped,
// not fatal: the next refresh downloads the latest release again, and
// AniBridge and Anime-Lists answer until then.
func loadAnimap(m *mapping.Store, dir string) mapping.AnimapMeta {
	var meta mapping.AnimapMeta
	if raw, e := readCached(filepath.Join(dir, animapMetaFile)); e == nil {
		if json.Unmarshal(raw, &meta) != nil {
			meta = mapping.AnimapMeta{}
		}
	}
	data, e := readCached(filepath.Join(dir, animapFile))
	if os.IsNotExist(e) {
		return mapping.AnimapMeta{Error: meta.Error, ErrorAt: meta.ErrorAt}
	}
	if e == nil {
		var parsed *mapping.Animap
		if parsed, e = m.LoadAnimap(data, meta.Tag); e == nil {
			if meta.SHA256 != parsed.Source.SHA256 {
				// The state does not describe this copy; check again.
				meta = mapping.AnimapMeta{SHA256: parsed.Source.SHA256, GeneratedAt: parsed.GeneratedAt}
			}
			return meta
		}
	}
	m.DropAnimap()
	return mapping.AnimapMeta{Error: "saved animap copy unreadable: " + e.Error(), ErrorAt: time.Now().UTC()}
}
func enabled(v *bool) bool { return v == nil || *v }
func (a *Adapter) refresh(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	interval := time.Duration(a.config.MappingUpdateHours) * time.Hour
	if interval == 0 {
		interval = 24 * time.Hour
	}
	if !a.lastRefresh.IsZero() && time.Since(a.lastRefresh) < interval {
		return nil
	}
	// Each source updates separately. A failed fetch never replaces its last
	// valid in-memory snapshot or its cached source bytes.
	var failures, cacheFailures []error
	if e := a.refreshAnimap(ctx, interval); e != nil {
		failures = append(failures, fmt.Errorf("animap: %w", e))
	}
	if e := saveAnimapMeta(a.stateDir, a.animap); e != nil {
		cacheFailures = append(cacheFailures, fmt.Errorf("%s: %w", animapMetaFile, e))
	}
	for _, v := range []struct {
		name, url string
		update    func(context.Context, string) (mapping.Source, []byte, error)
	}{{"anibridge-v3.json", a.config.AniBridgeURL, a.mapping.UpdateAniBridge}, {"anime-lists.xml", a.config.AnimeListsURL, a.mapping.UpdateAnimeLists}} {
		_, data, e := v.update(ctx, v.url)
		if e != nil {
			failures = append(failures, fmt.Errorf("%s: %w", v.name, e))
			a.failed[v.name] = e.Error()
			continue
		}
		delete(a.failed, v.name)
		if e = saveSnapshot(a.stateDir, v.name, data); e != nil {
			cacheFailures = append(cacheFailures, fmt.Errorf("%s cache: %w", v.name, e))
		}
	}
	if len(cacheFailures) > 0 {
		return errors.Join(cacheFailures...)
	}
	if !a.mapping.HasSnapshots() {
		return errors.Join(failures...)
	}
	a.lastRefresh = time.Now()
	return nil
}

// refreshAnimap checks animap at most once per interval, across restarts:
// the check time is saved with the copy. A failure keeps the held copy.
func (a *Adapter) refreshAnimap(ctx context.Context, interval time.Duration) error {
	url := a.config.AnimapURL
	if url == "" {
		url = mapping.DefaultAnimapURL
	}
	held := a.animap
	now := time.Now()
	if a.mapping.Animap() != nil && held.URL == url && !held.CheckedAt.After(now) && now.Sub(held.CheckedAt) < interval {
		return nil
	}
	// On failure, meta is the held state.
	meta, data, e := a.mapping.UpdateAnimap(ctx, url, held)
	if e == nil && data != nil {
		if e = saveSnapshot(a.stateDir, animapFile, data); e != nil {
			// The new copy is in use but not saved; check again next time.
			meta.CheckedAt = time.Time{}
			e = fmt.Errorf("cache: %w", e)
		}
	}
	if e != nil {
		meta.Error, meta.ErrorAt = e.Error(), now.UTC()
	}
	a.animap = meta
	return e
}
func saveAnimapMeta(dir string, meta mapping.AnimapMeta) error {
	data, e := json.MarshalIndent(meta, "", "  ")
	if e != nil {
		return e
	}
	return saveSnapshot(dir, animapMetaFile, append(data, '\n'))
}

// Status describes the anime mapping data for the Theme Songs page.
func (a *Adapter) Status() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	var out []string
	x := a.mapping.Animap()
	switch {
	case x != nil:
		line := fmt.Sprintf("Anime mappings: animap %s, built %s (%s), checked %s; AniBridge and Anime-Lists are fallbacks.", x.Source.Version, x.GeneratedAt.Format(time.DateOnly), age(now, x.GeneratedAt), age(now, a.animap.CheckedAt))
		if a.animap.Error != "" {
			line = fmt.Sprintf("Anime mappings: animap update failed %s (%s); still using animap %s, built %s (%s). AniBridge and Anime-Lists are fallbacks.", age(now, a.animap.ErrorAt), a.animap.Error, x.Source.Version, x.GeneratedAt.Format(time.DateOnly), age(now, x.GeneratedAt))
		}
		out = append(out, line)
	case a.animap.Error != "":
		out = append(out, fmt.Sprintf("Anime mappings: animap unavailable (%s, %s); AniBridge and Anime-Lists answer alone.", a.animap.Error, age(now, a.animap.ErrorAt)))
	}
	for _, name := range []string{"anibridge-v3.json", "anime-lists.xml"} {
		if e := a.failed[name]; e != "" {
			out = append(out, fmt.Sprintf("Anime mappings: %s update failed (%s); the last good copy stays in use.", strings.TrimSuffix(strings.TrimSuffix(name, ".json"), ".xml"), e))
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
		if ids, ok := a.config.ManualMappings[mapKey(p.kind, p.id, n)]; ok {
			if len(ids) == 0 {
				return mapping.Result{Status: mapping.Missing, Reason: "manual mapping disabled"}, nil
			}
			return r.Resolve(mapping.Query{Provider: p.kind, ID: p.id, Season: n, ManualAniDBIDs: ids}), nil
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
func sameIDs(a, b []mapping.Match) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].AniDBID != b[i].AniDBID || a[i].Scope != b[i].Scope {
			return false
		}
	}
	return true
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
		mapped, e := a.resolve(t)
		if e != nil {
			return false, e
		}
		if mapped.Status != mapping.Missing {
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
	for _, id := range ids {
		all = append(all, found[id]...)
	}
	override := a.config.SelectionOverrides[targetKey(t)]
	opts := animethemes.Options{OP: enabled(a.config.OP), ED: enabled(a.config.ED), AllDistinct: a.config.AllDistinct || len(override) > 0, AllowSpoiler: a.config.AllowSpoiler, AllowNSFW: a.config.AllowNSFW, AllowOverlap: a.config.AllowOverlap}
	selected := animethemes.Select(all, opts)
	allowed := map[string]bool{}
	for _, id := range override {
		allowed[id] = true
	}
	out := make([]pluginapp.Candidate, 0, len(selected.Candidates))
	provenanceByID := map[int]string{}
	for _, m := range mapped.Matches {
		n, _ := strconv.Atoi(m.AniDBID)
		provenanceByID[n] = m.Source
	}
	for _, c := range selected.Candidates {
		id := fmt.Sprintf("animethemes-%d-%d", c.ThemeID, c.AudioID)
		if len(override) > 0 && !allowed[id] {
			continue
		}
		title := c.Title
		if title == "" {
			title = fmt.Sprintf("%s%d", c.Type, c.Sequence)
		}
		out = append(out, pluginapp.Candidate{ID: id, Title: title, URL: c.URL, Extension: c.Extension, Provenance: fmt.Sprintf("%s:%s;anidb:%d;anime:%d", provenanceByID[c.AniDBID], mapped.Provenance.SHA256, c.AniDBID, c.AnimeID)})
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
