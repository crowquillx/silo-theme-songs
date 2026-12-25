package pluginapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
	"github.com/crowquillx/silo-theme-songs/pkg/engine"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
	"github.com/hashicorp/go-hclog"
	"google.golang.org/protobuf/types/known/structpb"
)

type Row struct {
	Item        string `json:"item"`
	ItemID      string `json:"item_id"`
	Season      int    `json:"season"`
	Destination string `json:"destination,omitempty"`
	Source      string `json:"source,omitempty"`
	Theme       string `json:"theme,omitempty"`
	Action      string `json:"action"`
	Reason      string `json:"reason,omitempty"`
	// NextTry is the day, in UTC, from which scheduled runs try again.
	NextTry    string                     `json:"next_try,omitempty"`
	Candidates []provider.ReviewCandidate `json:"candidates,omitempty"`
}
type Report struct {
	State string    `json:"state"`
	Mode  string    `json:"mode"`
	At    time.Time `json:"at"`
	// NewItems marks a run limited to items added since the last run.
	NewItems bool `json:"new_items,omitempty"`
	// Partial marks a run that could not read some items or libraries.
	Partial    bool     `json:"partial"`
	Rows       []Row    `json:"rows"`
	Errors     []string `json:"errors,omitempty"`
	Notices    []string `json:"notices,omitempty"`
	Downloaded int      `json:"downloaded"`
	Truncated  bool     `json:"truncated,omitempty"`
	Message    string   `json:"message,omitempty"`
	// Summary counts every row, including rows past the display limit.
	Summary []SummaryRow `json:"summary,omitempty"`
}

type SummaryRow struct {
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
	Count  int    `json:"count"`
}

const (
	displayRows  = 1000
	summaryLimit = 30
	maxRows      = 200000
	// maxScanRequests bounds how often the plugin asks Silo to scan one theme.
	maxScanRequests = 10
)

func (r *Report) add(row Row) {
	if len(r.Rows) >= maxRows {
		r.Truncated = true
		return
	}
	r.Rows = append(r.Rows, row)
}

func (r *Report) notice(text string) {
	if !slices.Contains(r.Notices, text) {
		r.Notices = append(r.Notices, text)
	}
}

// actionPriority orders rows so problems and planned work stay visible
// when the report is cut to its display limit.
func actionPriority(action string) int {
	switch action {
	case "read_failed", "download_failed", "prerequisite_failed", "needs_review", "selection_changed", "operator_review", "stale", "protected", "destination_unconfirmed", "pending":
		return 0
	case "downloaded", "would_download", "deferred", "removed", "would_remove", "would_adopt":
		return 1
	case "refused":
		return 2
	case "source_unavailable", "no_theme":
		return 3
	}
	return 4
}

// finish summarizes all rows, then keeps the most important ones.
func (r *Report) finish() {
	counts := map[SummaryRow]int{}
	for _, row := range r.Rows {
		counts[SummaryRow{Action: row.Action, Reason: row.Reason}]++
	}
	r.Summary = r.Summary[:0]
	for k, n := range counts {
		k.Count = n
		r.Summary = append(r.Summary, k)
	}
	slices.SortFunc(r.Summary, func(a, b SummaryRow) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return strings.Compare(a.Action+a.Reason, b.Action+b.Reason)
	})
	if len(r.Summary) > summaryLimit {
		r.Summary = r.Summary[:summaryLimit]
	}
	slices.SortStableFunc(r.Rows, func(a, b Row) int { return actionPriority(a.Action) - actionPriority(b.Action) })
	if len(r.Rows) > displayRows {
		// A copy, so the kept report does not hold every row in memory.
		r.Rows = slices.Clone(r.Rows[:displayRows])
		r.Truncated = true
	}
}

// Provider names identify each source's engine, owner markers and file
// names. They match the names the separate plugins used before 0.2.0.
const (
	generalName = "general"
	animeName   = "animethemes"
)

// source is one theme provider with its own state.
type source struct {
	name     string
	anime    bool
	provider Provider
	engine   *engine.Engine
}

type Server struct {
	pluginv1.UnimplementedScheduledTaskServer
	pluginv1.UnimplementedHttpRoutesServer
	pluginv1.UnimplementedEventConsumerServer
	pluginv1.UnimplementedConfigurationChecksServer
	mu           sync.RWMutex
	work         sync.Mutex
	manifest     *pluginv1.PluginManifest
	factory      Factory
	animeFactory Factory
	cfg          Config
	raw          map[string]any // settings as Silo stored them
	configErr    error
	client       *siloapi.Client
	general      *source
	anime        *source
	report       Report // the last full or requested run
	newReport    Report // the last run for new items
	progress     string
	log          hclog.Logger
	jobs         map[string]*job // background task runs by mode, guarded by mu
	jobCtx       context.Context
	cancelJobs   context.CancelFunc

	// legacyAnime reports whether the separate AnimeThemes plugin runs.
	legacyAnime func(context.Context) bool
	// auto turns on automatic runs; the CLI leaves it off.
	auto bool
	// active is set by the first task, event or page request. Automatic runs
	// wait for it; see activate.
	active bool
	// stopAuto ends the current automate loop; loops counts the loops started.
	stopAuto     context.CancelFunc
	loops        int
	startDelay   time.Duration
	scanDelay    time.Duration
	confirmWaits []time.Duration
	scanned      map[string]bool
	scanTimer    *time.Timer
	// looking is set while runNewItems lists libraries.
	looking bool
	// lookRetries counts the looks planned since the last one that worked.
	lookRetries int
	// keepAlive tells the host the plugin is still working, every
	// keepAliveEvery while a run lasts; see hostKeepAlive.
	keepAlive      func(context.Context) error
	keepAliveEvery time.Duration
	// libs is the last library list read from client, by a read that started
	// at libsAt, for the status page to show while Silo is slow to answer.
	// libsRead is the page's read under way, if any.
	libs     []siloapi.Library
	libsAt   time.Time
	libsRead *libraryRead
	// pageWait is how long the status page waits for Silo's library list when
	// it has an earlier one, and firstPageWait when it has none. The first
	// list can take two requests, one for the profile, so firstPageWait still
	// shows it when Silo needs a second for each.
	pageWait, firstPageWait time.Duration
}

type job struct {
	done   chan struct{}
	cancel context.CancelFunc
	report Report
}

// New returns a server for the general provider factory and, when anime is
// not nil, the AnimeThemes provider factory.
func New(m *pluginv1.PluginManifest, general, anime Factory) *Server {
	s := &Server{
		manifest:       m,
		factory:        general,
		animeFactory:   anime,
		configErr:      errNoAPIKey,
		report:         Report{State: "not_configured", Rows: []Row{}},
		jobs:           map[string]*job{},
		log:            hclog.NewNullLogger(),
		startDelay:     20 * time.Second,
		scanDelay:      time.Minute,
		confirmWaits:   []time.Duration{time.Second, 2 * time.Second, 4 * time.Second},
		scanned:        map[string]bool{},
		legacyAnime:    legacyAnimeEnabled,
		keepAlive:      hostKeepAlive,
		keepAliveEvery: 5 * time.Minute,
		pageWait:       300 * time.Millisecond,
		firstPageWait:  3 * time.Second,
	}
	s.jobCtx, s.cancelJobs = context.WithCancel(context.Background())
	return s
}

// stopJobs cancels background task runs so configuration changes do not wait
// behind them. Later runs use a fresh context.
func (s *Server) stopJobs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelJobs()
	s.jobCtx, s.cancelJobs = context.WithCancel(context.Background())
	if s.scanTimer != nil {
		s.scanTimer.Stop()
		s.scanTimer = nil
	}
}

// configure receives Silo's settings. Silo calls it when it starts the plugin.
// After an administrator saves the settings, Silo stops the plugin and starts
// it again only for the next task, event or page request. Silo also calls
// configure with unsaved settings on a temporary process for Check
// Connection, so configure starts no runs; see activate. Settings the plugin
// cannot use leave it unconfigured with the problem on its status page, so
// the page and the settings check keep working.
func (s *Server) configure(ctx context.Context, entries []*pluginv1.ConfigEntry) error {
	var raw map[string]any
	for _, entry := range entries {
		if entry.GetKey() == "settings" {
			raw = entry.GetValue().AsMap()
		}
	}
	// ConfigureLocal logs and records its own problems.
	if cfg, err := parseSettings(raw); err == nil {
		_ = s.ConfigureLocal(ctx, cfg)
	} else {
		s.log.Warn("settings incomplete", "problem", err)
		_ = s.unconfigure(err)
	}
	s.mu.Lock()
	s.raw = raw
	s.mu.Unlock()
	return nil
}

// parseSettings decodes the settings entry Silo stores.
func parseSettings(raw map[string]any) (Config, error) {
	cfg := Defaults()
	if len(raw) == 0 {
		return cfg, errNoAPIKey
	}
	settings := maps.Clone(raw)
	if e := decodeFormText(settings); e != nil {
		return cfg, e
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return cfg, errors.New("invalid plugin settings")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if e := d.Decode(&cfg); e != nil {
		return cfg, fmt.Errorf("invalid plugin settings: %v", e)
	}
	return cfg, nil
}

// unconfigure closes the sources and records why the plugin cannot run.
func (s *Server) unconfigure(problem error) error {
	s.stopJobs()
	s.work.Lock()
	defer s.work.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.closeSources()
	s.client = nil
	s.dropLibrariesLocked()
	s.cfg = Config{}
	s.configErr = problem
	s.automateLocked()
	s.report = Report{State: "not_configured", Rows: []Row{}}
	s.newReport = Report{}
	return err
}

func (s *Server) closeSources() error {
	var errs []error
	for _, src := range []*source{s.general, s.anime} {
		if src != nil && src.engine != nil {
			errs = append(errs, src.engine.Close())
		}
	}
	s.general, s.anime = nil, nil
	return errors.Join(errs...)
}

// ConfigureLocal applies decoded settings. It returns the problem when the
// settings cannot be used, which also leaves the plugin unconfigured.
func (s *Server) ConfigureLocal(ctx context.Context, cfg Config) error {
	cfg = cfg.withDefaults(ctx, s.manifest.GetPluginId())
	cfg.Log = s.log
	fail := func(e error) error {
		s.log.Warn("configuration rejected", "error", e)
		_ = s.unconfigure(e)
		return e
	}
	if e := cfg.Validate(); e != nil {
		return fail(e)
	}
	client, e := siloapi.New(cfg.siloURL, cfg.APIKey, cfg.ProfileID)
	if e != nil {
		return fail(e)
	}
	client.SetTimeout(cfg.requestTimeout())
	s.stopJobs()
	s.work.Lock()
	s.mu.Lock()
	if s.general != nil && s.cfg.StateDir != cfg.StateDir {
		s.mu.Unlock()
		s.work.Unlock()
		return errors.New("restart the plugin before changing state_dir")
	}
	general := s.general
	if general == nil {
		store, e := engine.Open(cfg.StateDir, generalName)
		if e != nil {
			s.mu.Unlock()
			s.work.Unlock()
			return fail(e)
		}
		general = &source{name: generalName, engine: store}
	}
	p, e := s.factory(cfg)
	if e != nil {
		if s.general == nil {
			general.engine.Close()
		}
		s.mu.Unlock()
		s.work.Unlock()
		return fail(e)
	}
	general.provider = p
	// AnimeThemes opens on the next run with the new settings.
	if s.anime != nil {
		s.anime.provider = nil
	}
	s.cfg = cfg
	s.client = client
	s.dropLibrariesLocked()
	s.general = general
	s.configErr = nil
	if s.report.State == "not_configured" {
		s.report = Report{State: "configured", Rows: []Row{}}
	}
	s.automateLocked()
	s.mu.Unlock()
	s.work.Unlock()
	s.log.Info("configured", "silo_url", cfg.siloURL, "libraries", cfg.LibraryIDs, "skipped_libraries", cfg.SkipLibraryIDs, "state_dir", cfg.StateDir, "dry_run", cfg.dryRun(), "anime_themes", cfg.animeEnabled(), "primary_profile", cfg.ProfileID == "")
	return nil
}

func (s *Server) Close() error {
	s.stopJobs()
	s.work.Lock()
	defer s.work.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLibrariesLocked()
	return s.closeSources()
}

// animeSource returns AnimeThemes for a run, opening it on first use, or nil
// when it is turned off or the separate AnimeThemes plugin still runs. The
// caller holds s.work.
func (s *Server) animeSource(ctx context.Context, cfg Config, report *Report) (*source, bool) {
	if !cfg.animeEnabled() || s.animeFactory == nil {
		return nil, false
	}
	dir := filepath.Join(cfg.StateDir, "anime")
	s.mu.RLock()
	src := s.anime
	s.mu.RUnlock()
	if s.legacyAnime(ctx) {
		report.notice("AnimeThemes is now part of Theme Songs. Uninstall the separate AnimeThemes plugin so Theme Songs can manage anime themes; until then, anime libraries are left to it.")
		// Open existing AnimeThemes state so the run can leave the series
		// it manages alone.
		if src == nil {
			if _, err := os.Lstat(filepath.Join(dir, "state.json")); err == nil {
				if store, err := engine.Open(dir, animeName); err == nil {
					s.mu.Lock()
					s.anime = &source{name: animeName, anime: true, engine: store}
					s.mu.Unlock()
				}
			}
		}
		return nil, true
	}
	if src != nil && src.provider != nil {
		return src, false
	}
	if src == nil {
		if copied, err := migrateLegacyAnime(cfg.cacheDir, dir); err != nil {
			report.Errors = append(report.Errors, "AnimeThemes: "+err.Error())
			return nil, false
		} else if copied {
			s.log.Info("copied the AnimeThemes plugin's state", "state_dir", dir)
		}
		store, err := engine.Open(dir, animeName)
		if err != nil {
			report.Errors = append(report.Errors, "AnimeThemes: "+err.Error())
			return nil, false
		}
		src = &source{name: animeName, anime: true, engine: store}
	}
	animeCfg := cfg
	animeCfg.StateDir = dir
	p, err := s.animeFactory(animeCfg)
	if err != nil {
		report.Errors = append(report.Errors, "AnimeThemes: "+err.Error())
		if s.anime == nil {
			src.engine.Close()
		}
		return nil, false
	}
	src.provider = p
	s.mu.Lock()
	s.anime = src
	s.mu.Unlock()
	return src, false
}

func taskMode(key string) string {
	for _, v := range []string{"preview", "reconcile", "sync"} {
		if key == v || strings.HasSuffix(key, ":"+v) || strings.HasSuffix(key, "_"+v) || strings.HasSuffix(key, "/"+v) {
			// Reconcile was a separate task before 0.2.0; every run now
			// rechecks published themes.
			if v == "reconcile" {
				return "sync"
			}
			return v
		}
	}
	return ""
}

func (s *Server) Run(ctx context.Context, req *pluginv1.RunScheduledTaskRequest) (*pluginv1.RunScheduledTaskResponse, error) {
	s.activate()
	mode := taskMode(req.GetTaskKey())
	if mode == "" {
		return nil, errors.New("unknown theme task")
	}
	j := s.start(mode, nil, false)
	// Answer shortly before the RPC deadline; the run itself continues.
	var budget <-chan time.Time
	if deadline, ok := ctx.Deadline(); ok {
		t := time.NewTimer(time.Until(deadline) - time.Second)
		defer t.Stop()
		budget = t.C
	}
	report := Report{State: "running", Mode: mode, At: time.Now().UTC(), Rows: []Row{}, Message: "The task continues in the background. The Theme Songs status page shows its result."}
	select {
	case <-j.done:
		report = j.report
	case <-budget:
	case <-ctx.Done():
		// Silo cancelled the task; a deadline only ends this RPC.
		if errors.Is(ctx.Err(), context.Canceled) {
			s.forget(j)
			j.cancel()
			report.State = "cancelled"
			report.Message = ""
		}
	}
	data, e := json.Marshal(report)
	if e != nil {
		return nil, e
	}
	var m map[string]any
	if e := json.Unmarshal(data, &m); e != nil {
		return nil, e
	}
	out, e := structpb.NewStruct(m)
	return &pluginv1.RunScheduledTaskResponse{Output: out}, e
}

// start runs a task detached from the caller. Silo gives each Run call a
// 10-second control deadline, far shorter than a library read or download.
// A run already in progress for the same work is reused. only limits a run
// to listed items per library; nil reads every selected library. fresh marks
// a run someone started from the page.
func (s *Server) start(mode string, only map[string][]string, fresh bool) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	// With dry run on, Download does what Preview does, so both share a run.
	key := mode
	if mode == "sync" && s.cfg.dryRun() {
		key = "preview"
	}
	if only != nil {
		key += ":new"
	}
	if j := s.jobs[key]; j != nil {
		s.log.Info("task joined a run already in progress", "task", mode)
		return j
	}
	ctx, cancel := context.WithCancel(s.jobCtx)
	j := &job{done: make(chan struct{}), cancel: cancel}
	s.jobs[key] = j
	go s.keepRunning(j.done)
	go func() {
		defer cancel()
		j.report = s.execute(ctx, mode, only, fresh)
		s.forget(j)
		close(j.done)
	}()
	return j
}

// keepRunning calls keepAlive every keepAliveEvery until done is closed.
// Silo stops a plugin after 30 minutes without a call in either direction,
// and a run's downloads and Silo API requests are not such calls.
func (s *Server) keepRunning(done <-chan struct{}) {
	t := time.NewTicker(s.keepAliveEvery)
	defer t.Stop()
	warned := false
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		// A tick and done can be ready together; never call after the run.
		select {
		case <-done:
			return
		default:
		}
		if err := s.keepAlive(context.Background()); err != nil {
			if !warned {
				s.log.Warn("cannot reach the host; Silo may stop the plugin during this run", "error", err)
				warned = true
			} else {
				s.log.Debug("keepalive failed", "error", err)
			}
		}
	}
}

// hostKeepAlive makes a cheap call back into the host. Silo counts the
// plugin's calls to the host as use, so it does not stop the process while a
// run continues. Silo does not honour a stay_running manifest setting yet.
func hostKeepAlive(ctx context.Context) error {
	host := sdkruntime.Host()
	if host == nil {
		return errors.New("host broker not available")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := host.GetHostInfo(ctx)
	return err
}

// setProgress updates the status of the running task.
func (s *Server) setProgress(format string, args ...any) {
	s.mu.Lock()
	s.progress = fmt.Sprintf(format, args...)
	s.mu.Unlock()
}

func (s *Server) forget(j *job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.jobs {
		if v == j {
			delete(s.jobs, k)
		}
	}
}

// run is the state of one Execute call.
type run struct {
	ctx     context.Context
	mode    string
	preview bool
	cfg     Config
	api     *siloapi.Client
	report  *Report
	// misses counts inline discovery checks that ran out of time in a row.
	misses int
	// scanUnavailable stops scan requests to a Silo without the API.
	scanUnavailable bool
	// limited marks a profile that may not play every file, or whose limits
	// are unknown; listing is canList's answer.
	limited bool
	listing *bool
	// deferred holds AnimeThemes' state while the separate AnimeThemes
	// plugin runs, so the series it already manages are left alone.
	deferred *source
	// animeTargets holds the targets of each series in the current library
	// that AnimeThemes is asked about.
	animeTargets map[string][]Target
	// dead holds the links whose video YouTube reported as gone.
	dead *deadLinks
	// returned holds, by folder, the records a run would make for themes
	// that have none. Only previews use it.
	returned map[string][]engine.Record
}

// extractionPaused explains a download skipped while the extractor circuit
// breaker is open.
const extractionPaused = "YouTube downloads are paused after repeated yt-dlp failures; the next daily run tries again"

// Execute runs a task. mode is "sync" or "preview"; only limits the run to
// listed items per library.
func (s *Server) Execute(ctx context.Context, mode string, only map[string][]string) Report {
	return s.execute(ctx, mode, only, false)
}

func (s *Server) execute(ctx context.Context, mode string, only map[string][]string, fresh bool) (report Report) {
	s.work.Lock()
	defer s.work.Unlock()
	report = Report{State: "complete", Mode: mode, At: time.Now().UTC(), NewItems: only != nil, Rows: []Row{}}
	s.setProgress("%s: starting", taskName(mode))
	s.log.Info("task started", "task", mode, "new_items", only != nil)
	defer func() {
		report.finish()
		s.logResult(report)
		s.mu.Lock()
		if only != nil {
			s.newReport = report
		} else {
			s.report = report
		}
		s.progress = ""
		s.mu.Unlock()
	}()
	s.mu.RLock()
	cfg, api, general, configErr := s.cfg, s.client, s.general, s.configErr
	s.mu.RUnlock()
	if general == nil {
		report.State = "not_configured"
		if configErr == nil {
			configErr = errNoAPIKey
		}
		report.Errors = []string{configErr.Error()}
		return
	}
	r := &run{ctx: ctx, mode: mode, preview: mode == "preview" || cfg.dryRun(), api: api, report: &report, limited: true}
	if e := api.ThemeCapability(ctx); e != nil {
		report.State = "prerequisite_failed"
		report.Errors = append(report.Errors, e.Error())
		r.preview = true
	}
	started := time.Now().UTC()
	libs, e := api.Libraries(ctx)
	if e != nil {
		report.State = "prerequisite_failed"
		report.Errors = append(report.Errors, e.Error())
		return
	}
	// The client cannot change during a run, as that needs s.work.
	s.mu.Lock()
	s.keepLibrariesLocked(libs, started)
	s.mu.Unlock()
	if limits, ok, e := api.ProfileLimits(ctx); e != nil {
		s.log.Warn("profile limits unavailable", "error", e)
	} else if ok {
		r.limited = limits.MaxPlaybackQuality != ""
		if limits.Any() {
			report.notice(profileLimitsNotice(limits))
		}
	}
	settings := cfg // as configured, for the run schedule
	cfg.Policy = cfg.policy(libs)
	r.cfg = cfg
	var selected []siloapi.Library
	for _, lib := range libs {
		if cfg.selected(lib) {
			selected = append(selected, lib)
		}
	}
	for _, id := range cfg.LibraryIDs {
		if !slices.ContainsFunc(libs, func(l siloapi.Library) bool { return l.ID == id }) {
			report.Errors = append(report.Errors, "selected library is unavailable: "+id)
			report.State = "prerequisite_failed"
		}
	}
	s.warnUnknownLibraries(cfg, libs, &report)
	if len(selected) == 0 {
		report.State = "prerequisite_failed"
		report.Errors = append(report.Errors, "No movie or series libraries are selected. Choose libraries on the Theme Songs page or in the plugin's settings.")
		return
	}
	anime, deferred := s.animeSource(ctx, cfg, &report)
	if deferred {
		s.mu.RLock()
		r.deferred = s.anime
		s.mu.RUnlock()
	}
	sources := []*source{general}
	if anime != nil {
		if p, ok := anime.provider.(Planner); ok {
			defer p.Plan(nil)
		}
		sources = append(sources, anime)
	}
	if !r.preview {
		for _, src := range sources {
			if _, e := src.engine.Recover(ctx); e != nil {
				report.Errors = append(report.Errors, e.Error())
			}
		}
	}
	r.dead = openDeadLinks(cfg.StateDir, fresh)
	if !r.preview {
		defer func() {
			if e := r.dead.save(); e != nil {
				s.log.Warn("cannot save which videos are gone", "error", e)
			}
		}()
	}
	if o, ok := general.provider.(RunObserver); ok {
		o.BeginRun(only == nil, fresh)
		defer func() {
			if e := o.EndRun(report.State != "cancelled" && !report.Partial); e != nil {
				s.log.Warn("cannot save theme links", "error", e)
			}
		}()
	}
	read, state := map[string][]string{}, map[string]listed{}
	reads := map[string]map[string]clean{}
	// unwritable marks a run that skipped a library Silo cannot write to.
	// The fix is a setting outside Silo, so the run does not count as the
	// day's full run and the next hourly check tries again.
	unwritable := false
	for _, lib := range selected {
		if only != nil && only[lib.ID] == nil {
			continue
		}
		if !lib.Enabled {
			report.add(Row{Item: lib.Name, Action: "refused", Reason: "library is disabled"})
			continue
		}
		if deferred && slices.Contains(cfg.AnimeLibraryIDs, lib.ID) {
			report.add(Row{Item: lib.Name, Action: "excluded", Reason: "the separate AnimeThemes plugin manages this library"})
			continue
		}
		if problem := writable(cfg, lib); problem != "" {
			if r.preview {
				report.notice(problem + " Theme Songs can preview this library but cannot download to it.")
			} else {
				report.add(Row{Item: lib.Name, Action: "refused", Reason: problem})
				report.Errors = append(report.Errors, problem)
				unwritable = true
				continue
			}
		}
		s.log.Info("reading library", "library", lib.Name)
		progress := func(done, total int) {
			s.setProgress("%s: reading %s, %d of %d items", taskName(mode), lib.Name, done, total)
		}
		// Removals reported from here on may be missing from what is read.
		before, _ := readSchedule(cfg.StateDir)
		var inv siloapi.Inventory
		var kept map[string][]Row // items that need nothing and were not read
		var err error
		known := before.Reads[lib.ID]
		if fresh || before.Settings != settings.fingerprint() {
			known = nil
		}
		if only != nil {
			inv, err = api.InventoryItems(ctx, lib, only[lib.ID], progress)
		} else {
			inv, kept, err = s.readLibrary(r, lib, sources, known, progress)
		}
		if ctx.Err() != nil {
			report.State = "cancelled"
			return
		}
		for _, u := range inv.Unread {
			s.log.Warn("item read failed", "library", lib.Name, "item", u.Title, "content_id", u.ID, "endpoint", u.Err.Endpoint, "error", u.Err.Err)
		}
		if err != nil {
			s.log.Warn("library read failed", "library", lib.Name, "error", err)
			report.add(Row{Item: lib.Name, Action: "refused", Reason: err.Error()})
			report.Partial = true
			report.Errors = append(report.Errors, "Partial run: library "+lib.Name+" could not be read, so none of its items were checked. The next run tries again.")
			continue
		}
		var unread []string
		if n := len(inv.Unread); n > 0 {
			report.Partial = true
			report.Errors = append(report.Errors, fmt.Sprintf("Partial run: %d of %d items in library %s could not be read from Silo and were skipped. The next run tries them again.", n, n+len(inv.Items), lib.Name))
			for _, u := range inv.Unread {
				report.add(unreadRow(u))
				unread = append(unread, u.ID)
			}
		}
		state[lib.ID] = listed{Unread: unread, Removals: before.Removals[lib.ID]}
		ids := make([]string, 0, len(inv.Items))
		for _, item := range inv.Items {
			ids = append(ids, item.ID)
		}
		read[lib.ID], reads[lib.ID] = ids, map[string]clean{}
		if !r.preview && kept == nil {
			for _, src := range sources {
				s.maintain(r, src, lib)
			}
		}
		inv.Index()
		if anime != nil {
			s.planAnime(r, inv, general, anime)
		}
		for i, item := range inv.Items {
			if e := ctx.Err(); e != nil {
				report.State = "cancelled"
				return
			}
			s.setProgress("%s: checking %s, %d of %d items, %d downloaded", taskName(mode), lib.Name, i, len(inv.Items), report.Downloaded)
			if inv.Listed[item.ID] {
				for _, row := range kept[item.ID] {
					report.add(row)
				}
				reads[lib.ID][item.ID] = known[item.ID]
				continue
			}
			first := len(report.Rows)
			s.processItem(r, inv, item, general, anime)
			if c, ok := remember(&inv, item, report.Rows[first:]); ok && !report.Truncated {
				reads[lib.ID][item.ID] = c
			}
		}
	}
	if ctx.Err() != nil {
		report.State = "cancelled"
		return
	}
	if unwritable {
		report.Errors = append(report.Errors, "Silo's Docker Compose file mounts media read-only; remove :ro from the media volume and recreate the container.")
	}
	for _, src := range sources {
		if sr, ok := src.provider.(StatusReporter); ok {
			for _, text := range sr.Status() {
				report.notice(text)
			}
		}
	}
	if mode == "sync" && report.State != "prerequisite_failed" && !(unwritable && only == nil) {
		var libIDs []string
		for _, lib := range selected {
			libIDs = append(libIDs, lib.ID)
		}
		if e := recordRun(settings, only == nil, read, state, reads, libIDs); e != nil {
			report.Errors = append(report.Errors, "cannot save the run schedule: "+e.Error())
		}
	}
	if len(report.Errors) > 0 && report.State != "prerequisite_failed" && report.State != "cancelled" {
		report.State = "needs_attention"
	}
	if report.State == "complete" {
		hasReview := false
		for _, r := range report.Rows {
			if r.Action == "needs_review" {
				hasReview = true
			}
			if r.Action == "prerequisite_failed" {
				report.State = "prerequisite_failed"
				break
			}
			if r.Action == "deferred" && r.Reason == extractionPaused {
				report.State = "needs_attention"
			}
			if r.Action == "refused" || r.Action == "download_failed" || r.Action == "source_unavailable" || r.Action == "stale" || r.Action == "protected" || r.Action == "destination_unconfirmed" || r.Action == "selection_changed" || r.Action == "operator_review" {
				report.State = "needs_attention"
			}
		}
		if hasReview && report.State == "complete" {
			report.State = "needs_review"
		}
	}
	return
}

// unreadRow reports an item the library read left out. The endpoint names no
// item, so the summary counts items that failed the same way together.
func unreadRow(u siloapi.Unread) Row {
	title := u.Title
	if title == "" {
		title = u.ID
	}
	endpoint := strings.Replace(u.Err.Endpoint, u.ID, "{id}", 1)
	return Row{Item: title, ItemID: u.ID, Season: -1, Action: "read_failed", Reason: "GET " + endpoint + ": " + u.Err.Err.Error()}
}

// warnUnknownLibraries warns about library IDs in the AnimeThemes and skip
// settings that match none of Silo's libraries, such as a library that was
// deleted and added again under a new ID. Unknown library_ids already stop
// the run above. The settings still apply as written: AnimeThemes does not
// fall back to every series library.
func (s *Server) warnUnknownLibraries(cfg Config, libs []siloapi.Library, report *Report) {
	exists := func(id string) bool {
		return slices.ContainsFunc(libs, func(l siloapi.Library) bool { return l.ID == id })
	}
	for _, id := range cfg.SkipLibraryIDs {
		if !exists(id) {
			s.log.Warn("skipped library does not exist", "library", id)
		}
	}
	if len(cfg.AnimeLibraryIDs) == 0 {
		return
	}
	found := false
	for _, id := range cfg.AnimeLibraryIDs {
		if exists(id) {
			found = true
			continue
		}
		s.log.Warn("AnimeThemes library does not exist", "library", id)
		report.notice("AnimeThemes libraries lists library " + id + ", which does not exist in Silo.")
	}
	if !found && cfg.animeEnabled() {
		s.log.Warn("no AnimeThemes library exists, so AnimeThemes will not run", "anime_library_ids", cfg.AnimeLibraryIDs)
		report.notice("None of the AnimeThemes libraries exist in Silo, so AnimeThemes will not run. Correct the AnimeThemes libraries setting, or clear it to check every series library.")
	}
}

// writable describes why Silo cannot write to a library's folders, or
// returns "" when it can.
func writable(cfg Config, lib siloapi.Library) string {
	for _, server := range lib.Paths {
		local, err := cfg.Policy.Local(server)
		if err != nil {
			continue
		}
		switch err := syscall.Access(local, 2); {
		case errors.Is(err, syscall.EROFS):
			return fmt.Sprintf("%s is mounted read-only, so Theme Songs cannot save themes in library %s.", local, lib.Name)
		case errors.Is(err, syscall.EACCES):
			return fmt.Sprintf("Silo cannot write to %s, so Theme Songs cannot save themes in library %s.", local, lib.Name)
		}
	}
	return ""
}

// managesItem reports whether a source has a theme record for an item.
func managesItem(src *source, itemID string) bool {
	if src == nil {
		return false
	}
	return src.engine.Manages(itemID)
}

// seasonTargets returns one target per season with episodes on disk.
func seasonTargets(inv siloapi.Inventory, item siloapi.Item) []Target {
	var targets []Target
	files := inv.ItemFiles(item.ID)
	for _, season := range inv.Seasons[item.ID] {
		eps := []int{}
		paths := []string{}
		for _, f := range files {
			if f.Season == season.Number {
				eps = append(eps, f.Episode)
				paths = append(paths, f.Path)
			}
		}
		if len(eps) > 0 {
			targets = append(targets, Target{Item: item, Season: &season, Episodes: eps, Paths: paths})
		}
	}
	return targets
}

// planAnime collects the targets of the library's series that processItem will
// ask AnimeThemes about and announces them to the provider. A series no
// mapping knows is announced too; the provider finds nothing to look up in it.
func (s *Server) planAnime(r *run, inv siloapi.Inventory, general, anime *source) {
	r.animeTargets = map[string][]Target{}
	var plan []Target
	if r.cfg.animeLibrary(inv.Library.ID) {
		for _, item := range inv.Items {
			if r.ctx.Err() != nil {
				return
			}
			if item.Type != "series" || managesItem(general, item.ID) || slices.Contains(r.cfg.ExcludeItems, item.ID) {
				continue
			}
			targets := append([]Target{{Item: item}}, seasonTargets(inv, item)...)
			r.animeTargets[item.ID] = targets
			plan = append(plan, targets...)
		}
	}
	if p, ok := anime.provider.(Planner); ok {
		p.Plan(plan)
	}
}

// processItem picks the source for an item and handles its targets. Series
// that AnimeThemes maps get season themes from it; everything else gets one
// theme from ThemerrDB. An item keeps the source that already manages it.
func (s *Server) processItem(r *run, inv siloapi.Inventory, item siloapi.Item, general, anime *source) {
	if slices.Contains(r.cfg.ExcludeItems, item.ID) || managesItem(r.deferred, item.ID) {
		return
	}
	// The seasons share one read of the series folder.
	scan := r.cfg.Policy.Scan(inv, item)
	if targets := r.animeTargets[item.ID]; len(targets) > 0 && !managesItem(general, item.ID) && (managesItem(anime, item.ID) || !returned(general, scan, []Target{{Item: item}})) {
		claimed := managesItem(anime, item.ID) || returned(anime, scan, targets)
		if !claimed {
			claimed = true
			if c, ok := anime.provider.(Claimer); ok {
				var err error
				if claimed, err = c.Claims(r.ctx, targets); err != nil {
					r.report.add(Row{Item: item.Title, ItemID: item.ID, Season: -1, Action: "source_unavailable", Reason: "AnimeThemes: " + err.Error()})
					return
				}
			}
		}
		if claimed {
			for _, target := range targets {
				s.processTarget(r, anime, scan, inv, item, target)
			}
			return
		}
	}
	if item.Type == "movie" || item.Type == "series" {
		s.processTarget(r, general, scan, inv, item, Target{Item: item})
	}
}

func (s *Server) processTarget(r *run, src *source, scan *destinations.Scan, inv siloapi.Inventory, item siloapi.Item, target Target) {
	ctx, store, report := r.ctx, src.engine, r.report
	sn := -1
	if target.Season != nil {
		sn = target.Season.Number
	}
	row := Row{Item: item.Title, ItemID: item.ID, Season: sn}
	season := target.Season // as last read from Silo, like scan's inventory
	resolve := func() ([]destinations.Destination, bool) {
		dests, err := scan.Resolve(season)
		var link *destinations.UnknownSymlinkError
		if errors.As(err, &link) {
			// Shoko's VFS and similar tools add episode symlinks while a
			// long run is under way. Read the item's files again and retry
			// once; a symlink Silo still does not list waits for the next
			// run. Resolve never follows an unknown symlink either way.
			scan.Reset()
			if fresh, now, e := rereadItem(r, inv, item, target.Season); e != nil {
				s.log.Warn("cannot read item files again", "item", item.Title, "error", e)
			} else {
				// The other seasons keep their scan of the first inventory.
				scan, season = r.cfg.Policy.Scan(fresh, item), now
				dests, err = scan.Resolve(season)
			}
			if errors.As(err, &link) {
				s.log.Warn("unknown symlink; trying again next run", "item", item.Title, "season", sn, "symlink", link.Rel)
				row.Action = "deferred"
				row.Reason = err.Error() + "; Silo does not list it yet, so the next run tries again"
				report.add(row)
				return nil, false
			}
		}
		if err != nil {
			row.Action = "refused"
			row.Reason = err.Error()
			report.add(row)
		}
		return dests, err == nil
	}
	// An anime series has a theme of its own only with a manual fallback,
	// so its folder is checked only then; its seasons have their own.
	seriesLevel := src.anime && target.Season == nil
	var dests []destinations.Destination
	if !seriesLevel {
		var ok bool
		if dests, ok = resolve(); !ok {
			return
		}
	}
	if u, ok := src.provider.(LookupUser); ok && u.UsesLookup(target) {
		if reasons := userAudio(src, dests, scan.ReadDir); reasons != nil {
			// No answer could lead to a download, so do not ask.
			for i, dest := range dests {
				out := row
				out.Destination, out.Action, out.Reason = dest.ServerPath, "preserved", reasons[i]
				report.add(out)
			}
			return
		}
	}
	candidates, err := src.provider.Select(ctx, target)
	if err != nil {
		var review *provider.ReviewRequired
		if errors.As(err, &review) {
			row.Action = "needs_review"
			row.Reason = "Review the candidate links, then save one URL under provider.url_overrides for this item before extraction."
			row.Candidates = reviewCandidates(review.Candidates)
			report.add(row)
			return
		}
		row.Action = "source_unavailable"
		row.Reason = err.Error()
		report.add(row)
		return
	}
	if seriesLevel {
		if len(candidates) == 0 {
			return
		}
		var ok bool
		if dests, ok = resolve(); !ok {
			return
		}
	}
	if len(candidates) > 0 {
		if dests = s.adopt(r, src, row, dests, candidates, scan.ReadDir); len(dests) == 0 {
			return
		}
	}
	profile, redownload := r.cfg.audioProfile(), r.cfg.redownload()
	if src.anime && !redownload {
		var records []engine.Record
		for _, d := range dests {
			records = append(records, r.recordsAt(src, d.LocalPath, scan.ReadDir)...)
		}
		reportObsolete(report, records, dests, candidates)
	}
	if len(candidates) == 0 {
		// Nothing selected can also mean a source lacks data for now, so
		// managed themes stay even with redownload on.
		row.Action = "no_theme"
		report.add(row)
		return
	}
	confirmed := make([]bool, len(candidates))
	for _, dest := range dests {
		planned := map[string]bool{} // themes a preview would download here
		for i := 0; i < len(candidates); i++ {
			candidate := candidates[i]
			out := row
			out.Destination = dest.ServerPath
			out.Source = candidate.Provenance
			out.Theme = candidate.Title
			if dest.Fallback {
				out.Reason = "series-owned theme, inherited by season/episodes; the series page plays it too"
			}
			if candidate.ID == "" || !audioName("theme."+strings.TrimPrefix(candidate.Extension, ".")) {
				out.Action = "source_unavailable"
				out.Reason = "candidate has no stable ID or supported audio format"
				report.add(out)
				continue
			}
			stableID := sourceID(candidate)
			records := r.recordsAt(src, dest.LocalPath, scan.ReadDir)
			// replaces says why a download replaces a managed theme.
			replaces := ""
			if !src.anime && changedSelection(records, dest, stableID) {
				if !redownload {
					out.Action = "selection_changed"
					out.Reason = "existing managed theme preserved; review the changed source selection"
					report.add(out)
					continue
				}
				replaces = "the theme source changed"
			}
			if reason := existingAudio(dest, records, scan.ReadDir); reason != "" {
				out.Action = "preserved"
				out.Reason = reason
				report.add(out)
				continue
			}
			old, ok := existing(records, dest, stableID)
			if redownload {
				if cur, found := matching(records, dest, stableID, profile); found {
					old, ok = cur, true
				} else if ok && old.Status == engine.Discovered {
					ok, replaces = false, "the volume does not match Theme volume"
				}
			}
			if ok {
				if len(r.returned[dest.LocalPath]) > 0 {
					continue // listed as would_adopt
				}
				out.Action = string(old.Status)
				if old.Status == engine.Published {
					out.Action = "destination_unconfirmed"
					out.Reason = "downloaded; waiting for Silo to list it"
				}
				report.add(out)
				continue
			}
			if preflight, ok := src.provider.(interface {
				Preflight(context.Context, Candidate) error
			}); ok {
				if e := preflight.Preflight(ctx, candidate); e != nil {
					out.Action = "prerequisite_failed"
					out.Reason = e.Error()
					report.add(out)
					continue
				}
			}
			if replaces != "" {
				out.Reason = "replaces the current theme: " + replaces
			}
			if r.preview {
				if date := r.dead.planned(candidate); date != "" {
					out.Reason, out.NextTry = goneReason, date
				} else {
					planned[stableID] = true
				}
				out.Action = "would_download"
				report.add(out)
				continue
			}
			if r.cfg.MaxDownloads > 0 && report.Downloaded >= r.cfg.MaxDownloads {
				out.Action = "deferred"
				out.Reason = "per-run download limit; the next run continues"
				report.add(out)
				continue
			}
			if blocked(store.RecordsAt(dest.LocalPath), dest) {
				out.Action = "destination_unconfirmed"
				out.Reason = "waiting for Silo to list the previous theme in this folder"
				report.add(out)
				continue
			}
			confirmer, ok := src.provider.(Confirmer)
			confirm := ok && !confirmed[i]
			skipDead := func() bool {
				date := r.dead.skip(candidate)
				if date == "" {
					return false
				}
				out.Action = "download_failed"
				out.Reason, out.NextTry = goneReason, date
				report.add(out)
				return true
			}
			// A link still to be confirmed may have been replaced.
			if !confirm && skipDead() {
				continue
			}
			// Until here the scan only decided that there is nothing to do.
			// It can be older than a change to the folders, so read them
			// afresh before confirming a link or downloading.
			scan.Reset()
			fresh, ok := resolve()
			if !ok {
				return
			}
			if !slices.Contains(fresh, dest) {
				out.Action = "refused"
				out.Reason = errDestinationChanged.Error()
				report.add(out)
				continue
			}
			if reason := existingAudio(dest, records, scan.ReadDir); reason != "" {
				out.Action = "preserved"
				out.Reason = reason
				report.add(out)
				continue
			}
			if confirm {
				current, err := confirmer.Confirm(ctx, target, candidate)
				if err != nil {
					out.Action = "source_unavailable"
					out.Reason = err.Error()
					report.add(out)
					continue
				}
				confirmed[i] = true
				if current.ID != candidate.ID {
					// The link was replaced since it was saved. Check the new
					// one against this folder from the start.
					candidates[i] = current
					i--
					continue
				}
				// After Confirm, so that a replaced link is noticed at once.
				if skipDead() {
					continue
				}
			}
			s.setProgress("%s: downloading %s", taskName(r.mode), item.Title)
			staged, err := src.provider.Fetch(ctx, candidate)
			// The folders can change during a download, and publishing changes
			// them. Nothing reads the scan in between.
			scan.Reset()
			if provider.IsCode(err, provider.ExtractorBroken) {
				// Nothing was tried. Failed downloads are not saved, so the
				// next full run tries this item again; runs for new items
				// skip it as already known.
				out.Action = "deferred"
				out.Reason = extractionPaused
				report.add(out)
				continue
			}
			err = r.dead.learn(candidate, err)
			if err != nil {
				s.log.Warn("download failed", "item", item.Title, "season", sn, "error", err)
				out.Action = "download_failed"
				out.Reason, out.NextTry = err.Error(), r.dead.skip(candidate)
				report.add(out)
				continue
			}
			var published engine.Record
			if staged.Format != "mp3" {
				err = errors.New("provider did not produce MP3 audio")
			} else {
				output := candidate
				output.Extension = staged.Format
				published, err = store.PublishAudio(ctx, dest, stableID, profile, filename(src.name, output, profileTag(profile)), staged.Path, func(ctx context.Context) error { return revalidate(ctx, r.api, r.cfg, dest) })
			}
			if closeErr := staged.Close(); closeErr != nil {
				report.Errors = append(report.Errors, closeErr.Error())
			}
			if err != nil {
				s.log.Warn("publication refused", "item", item.Title, "season", sn, "error", err)
				out.Action = "refused"
				out.Reason = err.Error()
				report.add(out)
				continue
			}
			s.log.Info("theme downloaded", "item", item.Title, "season", sn, "destination", dest.ServerPath, "source", candidate.Provenance)
			out.Action = "downloaded"
			report.Downloaded++
			if !s.confirm(r, src, published) && replaces == "" {
				out.Reason = "Silo will list it after it scans the folder"
			}
			report.add(out)
		}
		if redownload {
			// After this folder's downloads, so its old themes go only
			// once their replacements are saved.
			s.removeMismatched(r, src, scan, item, sn, dest, candidates, planned, profile, func() error {
				scan.Reset()
				fresh, err := scan.Resolve(season)
				if err == nil && !slices.Contains(fresh, dest) {
					err = errDestinationChanged
				}
				return err
			})
		}
	}
}

// removeMismatched removes a folder's managed themes that the settings no
// longer select, or that were saved with other audio settings. It waits until
// every selected theme is saved there, or planned in a preview, so the folder
// is never left without one. Protected, stale and unconfirmed themes are left
// alone. prove reads the folder afresh before the first removal, as scan can be
// out of date.
func (s *Server) removeMismatched(r *run, src *source, scan *destinations.Scan, item siloapi.Item, season int, dest destinations.Destination, candidates []Candidate, planned map[string]bool, profile string, prove func() error) {
	records := r.recordsAt(src, dest.LocalPath, scan.ReadDir)
	wanted := map[string]bool{}
	for _, c := range candidates {
		if c.ID == "" {
			return
		}
		id := sourceID(c)
		wanted[id] = true
		cur, ok := matching(records, dest, id, profile)
		if !planned[id] && (!ok || cur.Status != engine.Published && cur.Status != engine.Discovered) {
			return
		}
	}
	proven, removed := false, false
	for _, rec := range records {
		if rec.LibraryID != dest.LibraryID || rec.LocalPath != dest.LocalPath || wanted[rec.SourceID] && rec.Audio == profile {
			continue
		}
		if rec.Status != engine.Published && rec.Status != engine.Discovered {
			continue
		}
		row := Row{Item: item.Title, ItemID: item.ID, Season: season, Destination: rec.ServerPath, Source: rec.SourceID, Theme: rec.Filename, Action: "would_remove", Reason: "does not match the settings; removed once its replacement is saved"}
		if !r.preview {
			if !proven {
				if err := prove(); err != nil {
					s.log.Warn("removal refused", "item", item.Title, "season", season, "error", err)
					row.Action, row.Reason = "refused", "cannot remove themes that do not match the settings: "+err.Error()
					r.report.add(row)
					return
				}
				proven = true
			}
			err := src.engine.Remove(r.ctx, rec)
			scan.Reset()
			if err != nil {
				s.log.Warn("removal refused", "item", item.Title, "season", season, "error", err)
				row.Action, row.Reason = "refused", "cannot remove a theme that does not match the settings: "+err.Error()
			} else {
				s.log.Info("theme removed", "item", item.Title, "season", season, "destination", rec.ServerPath, "theme", rec.Filename)
				row.Action, row.Reason = "removed", "did not match the settings"
				removed = true
			}
		}
		r.report.add(row)
	}
	if removed {
		// Silo drops the old theme when it scans the folder.
		s.scanPath(r, dest.LibraryID, filepath.Join(dest.ServerPath, "theme-music"))
	}
}

// rereadItem reads an item's files from Silo again and returns the library
// inventory with that item's files replaced, so files of other items in the
// same folders still count. It also returns the item's season with the same
// number from the new read.
func rereadItem(r *run, inv siloapi.Inventory, item siloapi.Item, season *siloapi.Season) (siloapi.Inventory, *siloapi.Season, error) {
	fresh, err := r.api.ItemInventory(r.ctx, inv.Library, item.ID)
	if err != nil {
		return inv, nil, err
	}
	out := inv
	out.Files = slices.DeleteFunc(slices.Clone(inv.Files), func(f siloapi.Membership) bool { return f.ItemID == item.ID })
	out.Files = append(out.Files, fresh.Files...)
	out.Seasons, out.Refusals, out.Unmatched = maps.Clone(inv.Seasons), maps.Clone(inv.Refusals), maps.Clone(inv.Unmatched)
	out.Seasons[item.ID] = fresh.Seasons[item.ID]
	out.Refusals[item.ID] = fresh.Refusals[item.ID]
	out.Unmatched[item.ID] = fresh.Unmatched[item.ID]
	if season == nil {
		return out, nil, nil
	}
	for _, v := range fresh.Seasons[item.ID] {
		if v.Number == season.Number {
			return out, &v, nil
		}
	}
	return inv, nil, errors.New("season moved or was removed")
}

// stampSaveEvery is how often maintain saves what it has read so far.
var stampSaveEvery = 5 * time.Minute

// maintain rechecks a library's published themes: their files, their
// destinations, and whether Silo lists them yet.
func (s *Server) maintain(r *run, src *source, lib siloapi.Library) {
	store, report := src.engine, r.report
	saveStamps := func() {
		if e := store.SaveStamps(); e != nil {
			// The themes are fine; the next run only reads them in full again.
			s.log.Warn("cannot save which themes were checked", "error", e)
		}
	}
	saved := time.Now()
	checked, forgotten := map[string]bool{}, map[string]bool{}
	for _, rec := range store.Records() {
		if rec.LibraryID != lib.ID || rec.Status == engine.Failed {
			continue
		}
		if !checked[rec.LocalPath] {
			checked[rec.LocalPath] = true
			left, e := store.Check(r.ctx, rec.Destination)
			if e != nil && folderDeleted(lib.Paths, rec) {
				left, e = nil, store.ForgetDeleted(rec.Destination)
			}
			if e != nil {
				report.Errors = append(report.Errors, e.Error())
			} else if len(left) == 0 {
				forgotten[rec.LocalPath] = true
				s.log.Info("theme folder was deleted; forgetting its themes", "destination", rec.ServerPath)
			}
			// Reading many themes in full can take hours, and the plugin may
			// be stopped meanwhile.
			if time.Since(saved) >= stampSaveEvery {
				saveStamps()
				saved = time.Now()
			}
		}
		if forgotten[rec.LocalPath] {
			continue
		}
		switch {
		case rec.Status == engine.Stale:
			// A destination that resolves exactly again is restored.
			if revalidate(r.ctx, r.api, r.cfg, rec.Destination) == nil {
				if _, e := store.Restore(r.ctx, rec.Destination); e != nil {
					report.Errors = append(report.Errors, e.Error())
				}
			}
		case rec.Destination.Fallback && rec.Status != engine.Protected && rec.Status != engine.Pending:
			if e := revalidate(r.ctx, r.api, r.cfg, rec.Destination); e != nil {
				recordRevalidationFailure(report, store, rec, e)
			}
		}
	}
	saveStamps()
	s.checkDiscovery(r, src, lib.ID)
}

// folderDeleted reports whether a record's folder was deleted rather than
// being on a disk that is not mounted. The library folder must still exist,
// and the nearest folder left above the deleted one must not be empty, as an
// unused mount point is.
func folderDeleted(roots []string, rec engine.Record) bool {
	if _, err := os.Lstat(rec.LocalPath); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	root := ""
	for _, r := range roots {
		if destinations.Within(r, rec.ServerPath) && len(r) > len(root) {
			root = r
		}
	}
	// Path mappings keep the folders below a library folder.
	below, err := filepath.Rel(root, rec.ServerPath)
	local, ok := strings.CutSuffix(rec.LocalPath, string(filepath.Separator)+below)
	if root == "" || err != nil || below == "." || !ok {
		return false
	}
	if _, err := os.Lstat(local); err != nil {
		return false
	}
	for dir := filepath.Dir(rec.LocalPath); destinations.Within(local, dir); dir = filepath.Dir(dir) {
		entries, err := os.ReadDir(dir)
		if !errors.Is(err, os.ErrNotExist) {
			return err == nil && len(entries) > 0
		}
	}
	return false
}

func discoveryBackoff(attempts int) time.Duration {
	return time.Minute << min(attempts, 8)
}

// checkDiscovery marks published themes Silo now lists, and asks Silo again
// to scan the others, with growing waits between checks.
func (s *Server) checkDiscovery(r *run, src *source, library string) {
	for _, rec := range src.engine.Records() {
		if rec.LibraryID != library || rec.Status != engine.Published {
			continue
		}
		if time.Since(rec.LastAttempt) < discoveryBackoff(rec.Attempts) {
			continue
		}
		found, err := s.discovered(r, src, rec)
		if err != nil {
			r.report.Errors = append(r.report.Errors, err.Error())
			continue
		}
		if found {
			continue
		}
		scan := rec.ScanRequests < maxScanRequests && !r.scanUnavailable
		if rec, err = src.engine.MarkAttempt(rec.Destination, rec.Filename, scan); err != nil {
			r.report.Errors = append(r.report.Errors, err.Error())
			continue
		}
		if scan {
			s.requestScan(r, rec)
		} else if rec.ScanRequests >= maxScanRequests {
			r.report.add(Row{ItemID: rec.Destination.ItemID, Season: rec.Destination.Season, Destination: rec.ServerPath, Theme: rec.Filename, Action: "destination_unconfirmed", Reason: "Silo has not listed this theme after repeated scans; check that the folder belongs to this item"})
		}
	}
}

// discovered checks whether Silo lists a published theme under its exact
// owner, and records it when it does.
func (s *Server) discovered(r *run, src *source, rec engine.Record) (bool, error) {
	title := strings.TrimSuffix(rec.Filename, filepath.Ext(rec.Filename))
	found, err := r.api.Discovered(r.ctx, rec.OwnerID, rec.LibraryID, title)
	if err != nil || !found {
		return false, err
	}
	_, err = src.engine.MarkDiscovered(rec.Destination, rec.Filename, rec.OwnerID, title)
	return err == nil, err
}

// requestScan asks Silo to scan a published theme file. It reports whether
// Silo accepted the request.
func (s *Server) requestScan(r *run, rec engine.Record) bool {
	return s.scanPath(r, rec.LibraryID, filepath.Join(rec.ServerPath, "theme-music", rec.Filename))
}

// scanPath asks Silo to scan one file or folder of a library.
func (s *Server) scanPath(r *run, library, path string) bool {
	if r.scanUnavailable {
		return false
	}
	err := r.api.RequestScan(r.ctx, library, path)
	switch {
	case err == nil:
		return true
	case errors.Is(err, siloapi.ErrScanUnavailable):
		r.scanUnavailable = true
		r.report.notice("This Silo version cannot scan single folders through its API, so new themes appear after its next library scan.")
	default:
		r.report.notice("Silo refused a scan request (" + err.Error() + "), so some new themes appear after its next library scan.")
	}
	return false
}

// confirm asks Silo to scan a theme just published and waits briefly for
// Silo to list it, so a folder can take its next theme in the same run.
// After three slow scans in a row, later themes in the run skip the wait.
func (s *Server) confirm(r *run, src *source, rec engine.Record) bool {
	rec, err := src.engine.MarkAttempt(rec.Destination, rec.Filename, !r.scanUnavailable)
	if err != nil || !s.requestScan(r, rec) || r.misses >= 3 {
		return false
	}
	for _, wait := range s.confirmWaits {
		select {
		case <-r.ctx.Done():
			return false
		case <-time.After(wait):
		}
		found, err := s.discovered(r, src, rec)
		if err != nil {
			return false
		}
		if found {
			r.misses = 0
			return true
		}
	}
	r.misses++
	return false
}

func taskName(mode string) string {
	if mode == "sync" {
		return "Download"
	}
	return "Preview"
}

// logResult writes one line per run plus one per kind of problem, so a large
// library does not produce a line per item.
func (s *Server) logResult(r Report) {
	s.log.Info("task finished", "task", r.Mode, "new_items", r.NewItems, "state", r.State, "partial", r.Partial, "downloaded", r.Downloaded, "rows", len(r.Rows), "seconds", int(time.Since(r.At).Seconds()))
	for _, e := range r.Errors {
		s.log.Warn("task error", "task", r.Mode, "error", e)
	}
	for _, row := range r.Summary {
		if actionPriority(row.Action) == 0 || row.Action == "refused" {
			s.log.Warn("items need attention", "task", r.Mode, "action", row.Action, "reason", row.Reason, "count", row.Count)
		}
	}
}

func existing(records []engine.Record, d destinations.Destination, id string) (engine.Record, bool) {
	for _, r := range records {
		if r.LocalPath == d.LocalPath && r.SourceID == id && r.Status != engine.Failed && r.Status != engine.Removing {
			return r, true
		}
	}
	return engine.Record{}, false
}

// matching is existing for a theme saved with the given audio settings.
func matching(records []engine.Record, d destinations.Destination, id, audio string) (engine.Record, bool) {
	for _, r := range records {
		if r.LocalPath == d.LocalPath && r.SourceID == id && r.Audio == audio && r.Status != engine.Failed && r.Status != engine.Removing {
			return r, true
		}
	}
	return engine.Record{}, false
}
func blocked(records []engine.Record, d destinations.Destination) bool {
	return slices.ContainsFunc(records, func(r engine.Record) bool {
		return r.LocalPath == d.LocalPath && (r.Status == engine.Published || r.Status == engine.Pending || r.Status == engine.Stale || r.Status == engine.Protected || r.Status == engine.Removing)
	})
}

func changedSelection(records []engine.Record, d destinations.Destination, id string) bool {
	return slices.ContainsFunc(records, func(r engine.Record) bool {
		return r.LibraryID == d.LibraryID && r.LocalPath == d.LocalPath && r.Status != engine.Failed && r.Status != engine.Removing && r.SourceID != id
	})
}

func reportObsolete(report *Report, records []engine.Record, dests []destinations.Destination, candidates []Candidate) {
	selected := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		if c.ID != "" {
			selected[sourceID(c)] = true
		}
	}
	for _, d := range dests {
		for _, r := range records {
			if r.LibraryID != d.LibraryID || r.LocalPath != d.LocalPath || r.Status == engine.Failed || r.Status == engine.Removing || selected[r.SourceID] {
				continue
			}
			if slices.ContainsFunc(report.Rows, func(row Row) bool {
				return row.Action == "operator_review" && row.Destination == r.ServerPath && row.Theme == r.Filename
			}) {
				continue
			}
			report.add(Row{ItemID: d.ItemID, Season: d.Season, Destination: r.ServerPath, Source: r.SourceID, Theme: r.Filename, Action: "operator_review", Reason: "managed theme is absent from the current selection; file preserved"})
		}
	}
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)
var reviewVideoID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
var safeSourceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,199}$`)
var visibleSourceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,63}$`)

func sourceID(c Candidate) string {
	if safeSourceID.MatchString(c.ID) {
		return c.ID
	}
	h := sha256.Sum256([]byte(c.ID))
	return "hash:" + hex.EncodeToString(h[:])
}

func filenameID(id string) string {
	if visibleSourceID.MatchString(id) {
		encoded := strings.NewReplacer("_", "_u", "-", "_h", ":", "-", ".", "_d").Replace(id)
		if len(encoded) <= 80 {
			return "id-" + encoded
		}
	}
	h := sha256.Sum256([]byte(id))
	return "hash-" + hex.EncodeToString(h[:8])
}

func reviewCandidates(in []provider.ReviewCandidate) []provider.ReviewCandidate {
	var out []provider.ReviewCandidate
	for _, c := range in {
		if len(out) == 8 {
			break
		}
		if !reviewVideoID.MatchString(c.ID) {
			continue
		}
		c.URL = "https://www.youtube.com/watch?v=" + c.ID
		c.Title = limitRunes(c.Title, 200)
		c.Channel = limitRunes(c.Channel, 100)
		if math.IsNaN(c.Duration) || math.IsInf(c.Duration, 0) || c.Duration < 0 || c.Duration > 900 {
			c.Duration = 0
		}
		if len(c.Reasons) > 5 {
			c.Reasons = c.Reasons[:5]
		}
		for i := range c.Reasons {
			c.Reasons[i] = limitRunes(c.Reasons[i], 200)
		}
		out = append(out, c)
	}
	return out
}

func limitRunes(s string, max int) string {
	r := []rune(s)
	if len(r) > max {
		r = r[:max]
	}
	return string(r)
}

// filename names a published theme. tag marks its audio settings.
func filename(name string, c Candidate, tag string) string {
	slug := strings.Trim(slugRE.ReplaceAllString(strings.ToLower(c.Title), "-"), "-")
	if len(slug) > 45 {
		slug = slug[:45]
	}
	if slug == "" {
		slug = "theme"
	}
	return fmt.Sprintf("%s-%s-%s%s.%s", name, filenameID(c.ID), slug, tag, strings.ToLower(strings.TrimPrefix(c.Extension, ".")))
}

// A failed API request or read of the folders cannot establish that an
// existing destination changed.
var errDestinationChanged = errors.New("destination ownership changed since preview")

func recordRevalidationFailure(report *Report, store *engine.Engine, r engine.Record, err error) {
	row := Row{ItemID: r.Destination.ItemID, Season: r.Destination.Season, Destination: r.ServerPath}
	if errors.Is(err, errDestinationChanged) {
		if e := store.MarkStale(r.Destination); e != nil {
			report.Errors = append(report.Errors, e.Error())
		}
		row.Action = "stale"
		row.Reason = "destination ownership changed; the file is kept, review it"
	} else {
		row.Action = "deferred"
		row.Reason = "ownership check unavailable; existing file preserved for retry"
		report.Errors = append(report.Errors, err.Error())
	}
	report.add(row)
}

func revalidate(ctx context.Context, api *siloapi.Client, c Config, old destinations.Destination) error {
	libs, e := api.Libraries(ctx)
	if e != nil {
		return e
	}
	c.Policy = c.policy(libs)
	for _, lib := range libs {
		if lib.ID != old.LibraryID || !lib.Enabled {
			continue
		}
		inv, e := api.ItemInventory(ctx, lib, old.ItemID)
		if e != nil {
			return e
		}
		for _, item := range inv.Items {
			if item.ID != old.ItemID {
				continue
			}
			var season *siloapi.Season
			if old.Season >= 0 {
				for _, v := range inv.Seasons[item.ID] {
					if v.Number == old.Season {
						season = &v
					}
				}
				if season == nil {
					return fmt.Errorf("%w: season moved or was removed", errDestinationChanged)
				}
			}
			dests, e := c.Policy.Resolve(inv, item, season)
			if engine.ReadFailed(e) {
				return e
			}
			if e != nil {
				return fmt.Errorf("%w: %v", errDestinationChanged, e)
			}
			if slices.Contains(dests, old) {
				return nil
			}
		}
	}
	return errDestinationChanged
}

// profileLimitsNotice tells the administrator that Silo hides some titles
// from the profile the plugin reads the catalog as, so they get no themes.
func profileLimitsNotice(l siloapi.ProfileLimits) string {
	var hidden []string
	if len(l.ExcludedTags) > 0 {
		hidden = append(hidden, "tagged "+orList(l.ExcludedTags))
	}
	if l.MaxContentRating != "" {
		hidden = append(hidden, "rated above "+l.MaxContentRating)
	}
	if l.MaxAdvisoryAge > 0 {
		hidden = append(hidden, fmt.Sprintf("with an advisory age above %d", l.MaxAdvisoryAge))
	}
	if len(hidden) == 0 {
		return ""
	}
	name := "The Silo profile Theme Songs reads the catalog as"
	if l.Name != "" {
		name = "The Silo profile " + l.Name + ", which Theme Songs reads the catalog as,"
	}
	limits := hidden[len(hidden)-1]
	if len(hidden) > 1 {
		// Tags already join with "or", so the limits take a comma before theirs.
		limits = strings.Join(hidden[:len(hidden)-1], ", ") + ", or " + limits
	}
	return name + " cannot see titles " + limits + ", so they get no themes. To include them, set Profile ID to a profile without these limits, or remove them from the profile."
}

// orList joins items as "a", "a or b" or "a, b or c".
func orList(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " or " + items[len(items)-1]
}
