package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/pluginapp"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
	"github.com/crowquillx/silo-theme-songs/pkg/tools"
)

type Options struct {
	URLs              map[string]string `json:"url_overrides"`
	Template          string            `json:"direct_template"`
	Hosts             []string          `json:"allowed_audio_hosts"`
	YTDLP             string            `json:"yt_dlp"`
	FFmpeg            string            `json:"ffmpeg"`
	JSRuntime         string            `json:"js_runtime"`
	ManageTools       *bool             `json:"manage_tools"` // nil means true
	MaxBytes          int64             `json:"max_bytes"`
	TimeoutSeconds    int               `json:"timeout_seconds"`
	Types             []string          `json:"types"`
	AssistedSearch    bool              `json:"assisted_search"`
	SearchSoundtrack  bool              `json:"search_soundtrack"`
	AllowCovers       bool              `json:"allow_covers"`
	AllowInstrumental bool              `json:"allow_instrumental"`
}
type App struct {
	opts       Options
	resolver   *provider.Resolver
	downloader *provider.Downloader
}

// New is the pluginapp.Factory for ThemerrDB, YouTube and direct audio.
func New(c pluginapp.Config) (pluginapp.Provider, error) {
	o := Options{YTDLP: "yt-dlp", FFmpeg: provider.BundledTool("ffmpeg"), MaxBytes: 80 << 20, TimeoutSeconds: 300, Types: []string{"series", "movie"}}
	if len(c.Provider) > 0 {
		d := json.NewDecoder(bytes.NewReader(c.Provider))
		d.DisallowUnknownFields()
		if e := d.Decode(&o); e != nil {
			return nil, errors.New("invalid Theme Songs provider settings")
		}
	}
	// The settings form's switches override the provider JSON.
	if c.ManageTools != nil {
		o.ManageTools = c.ManageTools
	}
	if c.AssistedSearch != nil {
		o.AssistedSearch = *c.AssistedSearch
	}
	if o.MaxBytes < 1 || o.MaxBytes > 512<<20 || o.TimeoutSeconds < 1 || o.TimeoutSeconds > 1200 {
		return nil, errors.New("invalid download size or time limit")
	}
	a := &App{opts: o, resolver: &provider.Resolver{DB: &provider.ThemerrDB{StateDir: c.StateDir, RecheckEveryRun: c.Redownload != nil && *c.Redownload}, AllowedDirectHosts: o.Hosts}, downloader: &provider.Downloader{Tools: provider.ToolPaths{YTDLP: o.YTDLP, FFmpeg: provider.DefaultTool(o.FFmpeg, "ffmpeg"), FFprobe: provider.DefaultTool(c.FFprobe, "ffprobe"), JSRuntime: o.JSRuntime}, StageParent: c.StateDir, AllowedDirectHosts: o.Hosts, MaxBytes: o.MaxBytes, MaxDuration: time.Duration(o.TimeoutSeconds) * time.Second, Loudness: c.LoudnessTarget()}}
	// Silo's Docker image has no yt-dlp or JavaScript runtime; install them
	// beneath the state directory unless the operator opts out.
	if o.ManageTools == nil || *o.ManageTools {
		a.downloader.Installer = &tools.Manager{Dir: filepath.Join(c.StateDir, "tools"), Log: c.Log}
	}
	return a, nil
}

// BeginRun and EndRun bound the state the ThemerrDB client keeps for a run.
func (a *App) BeginRun(full, fresh bool)  { a.resolver.DB.BeginRun(full, fresh) }
func (a *App) EndRun(complete bool) error { return a.resolver.DB.EndRun(complete) }

// Status reports a run in which ThemerrDB did not answer.
func (a *App) Status() []string {
	if a.resolver.DB.Missed() {
		return []string{"ThemerrDB did not answer every lookup of this run. Themes it found before were checked against their saved links. Items it could not look up are tried again by the next daily run, or when you choose Download now."}
	}
	return nil
}

func kindOf(t pluginapp.Target) provider.Kind {
	if t.Item.Type == "movie" {
		return provider.Movie
	}
	return provider.TV
}

// UsesLookup reports whether Select needs an answer from ThemerrDB, rather
// than only the settings or the item itself.
func (a *App) UsesLookup(t pluginapp.Target) bool {
	return slices.Contains(a.opts.Types, t.Item.Type) && a.opts.URLs[t.Item.ID] == "" && a.opts.Template == "" && provider.ValidTMDB(t.Item.TMDB)
}

// Confirm returns the theme to download for a selected one, whose saved link
// may be days old.
func (a *App) Confirm(ctx context.Context, t pluginapp.Target, c pluginapp.Candidate) (pluginapp.Candidate, error) {
	if !a.UsesLookup(t) {
		return c, nil
	}
	return a.lookup(ctx, t, true)
}

func (a *App) Select(ctx context.Context, t pluginapp.Target) ([]pluginapp.Candidate, error) {
	if !slices.Contains(a.opts.Types, t.Item.Type) {
		return nil, nil
	}
	c, e := a.lookup(ctx, t, false)
	if e != nil {
		if a.opts.AssistedSearch && (provider.IsCode(e, provider.Absent) || provider.IsCode(e, provider.MissingID)) && a.opts.URLs[t.Item.ID] == "" && a.opts.Template == "" {
			candidates, searchErr := a.downloader.Search(ctx, provider.SearchOptions{Title: t.Item.Title, Year: t.Item.Year, Soundtrack: a.opts.SearchSoundtrack, AllowCovers: a.opts.AllowCovers, AllowInstrumental: a.opts.AllowInstrumental})
			if searchErr != nil {
				return nil, searchErr
			}
			return nil, &provider.ReviewRequired{Candidates: candidates, Reason: "select a candidate and save its URL as an item override before downloading"}
		}
		return nil, e
	}
	return []pluginapp.Candidate{c}, nil
}

// lookup finds an item's theme link by override, template or ThemerrDB.
// confirm asks for a link current enough to download.
func (a *App) lookup(ctx context.Context, t pluginapp.Target, confirm bool) (pluginapp.Candidate, error) {
	s, e := a.resolver.Resolve(ctx, provider.Request{Kind: kindOf(t), IDs: provider.IDs{TMDB: t.Item.TMDB, TVDB: t.Item.TVDB, IMDB: t.Item.IMDB}, OverrideURL: a.opts.URLs[t.Item.ID], Template: a.opts.Template, Confirm: confirm})
	if e != nil {
		return pluginapp.Candidate{}, e
	}
	h := sha256.Sum256([]byte(s.URL))
	id := s.Origin + "-" + s.ProviderID + "-" + hex.EncodeToString(h[:10])
	return pluginapp.Candidate{ID: id, Title: t.Item.Title, URL: s.URL, Extension: s.Format, Provenance: s.Origin, Extract: s.Extract}, nil
}
func (a *App) Fetch(ctx context.Context, c pluginapp.Candidate) (*provider.StagedAudio, error) {
	return a.downloader.Fetch(ctx, provider.Source{URL: c.URL, Format: c.Extension, Origin: c.Provenance, Extract: c.Extract})
}
func (a *App) CanRelevel(ctx context.Context) error { return a.downloader.CanRelevel(ctx) }
func (a *App) Relevel(ctx context.Context, from float64, saved func(context.Context, io.Writer) error) (*provider.StagedAudio, error) {
	return a.downloader.Relevel(ctx, from, saved)
}
func (a *App) Preflight(ctx context.Context, c pluginapp.Candidate) error {
	_, e := a.downloader.Preflight(ctx, provider.Source{Format: c.Extension, Extract: c.Extract})
	return e
}

var _ pluginapp.Releveler = (*App)(nil)
