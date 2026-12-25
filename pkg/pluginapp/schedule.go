package pluginapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
	"google.golang.org/protobuf/types/known/structpb"
)

// Silo also stops a plugin process that has gone 30 minutes without a call in
// either direction (Silo-Server/silo-server#3960, 2026-11-12). Its own work,
// downloads included, does not count, so a run calls back into the host
// every few minutes; see keepAlive.
//
// The manifest gives the sync task a daily default schedule, which Silo runs
// until an administrator sets another (Silo-Server/silo-server#3551). The
// plugin also runs itself: a full run when its settings change or the last
// full run is a day old, and a run for new items after Silo scans a library.
// These runs need the plugin process. Silo stops it when the settings are
// saved and starts it again for the next task, event or page request, so
// Silo's daily task is what guarantees a run every day.

const (
	scheduleFile     = "schedule.json"
	maxScheduleBytes = 32 << 20
	fullRunInterval  = 24 * time.Hour
	scheduleCheck    = time.Hour
)

// schedule is saved in the state directory.
type schedule struct {
	Version     int       `json:"version"`
	LastFullRun time.Time `json:"last_full_run"`
	// Settings is the fingerprint of the settings the last full run used.
	Settings string `json:"settings"`
	// Known lists the items each library had at the last run.
	Known map[string][]string `json:"known"`
	// Listed describes how each library differed from Known when it was last
	// listed. Releases before it ignore it and drop it when they save; a
	// library without it is listed whole.
	Listed map[string]listed `json:"listed,omitempty"`
	// Removals counts the scans that reported missing files per library.
	Removals map[string]int `json:"removals,omitempty"`
	// Scans counts the scans noted per library since it was last listed. It is
	// saved so that a plugin stopped before that looks when it runs again.
	Scans map[string]int `json:"scans,omitempty"`
}

// pending names the libraries whose new items were not handled yet.
func (s schedule) pending() []string {
	var ids []string
	for id := range s.Scans {
		ids = append(ids, id)
	}
	for id, l := range s.Listed {
		if s.Scans[id] == 0 && (l.Due || len(l.Again) > 0) {
			ids = append(ids, id)
		}
	}
	return ids
}

// listed is what a listing of a library found beside its known items.
type listed struct {
	// Unread holds the items no run has read yet.
	Unread []string `json:"unread,omitempty"`
	// Gone holds the known items Silo no longer listed.
	Gone []string `json:"gone,omitempty"`
	// Removals is the library's count of such scans before the listing. When
	// the schedule has counted more since, known items may be gone without
	// being in Gone, and the next listing is of the whole library.
	Removals int `json:"removals,omitempty"`
	// Short counts the listings since the last one of the whole library.
	Short int `json:"short,omitempty"`
	// Due marks unread items for which a run was to start and none finished.
	Due bool `json:"due,omitempty"`
	// Early marks a listing made while scans were still coming in. A series
	// can still gain seasons then, so what the run reads goes into Again.
	Early bool `json:"early,omitempty"`
	// Again holds known items to read once more when the scans have settled.
	Again []string `json:"again,omitempty"`
}

func (l listed) equal(o listed) bool {
	return slices.Equal(l.Unread, o.Unread) && slices.Equal(l.Gone, o.Gone) && slices.Equal(l.Again, o.Again) &&
		l.Removals == o.Removals && l.Short == o.Short && l.Due == o.Due && l.Early == o.Early
}

// scheduleMu guards each change of the schedule file, from reading the old
// one to writing the new one.
var scheduleMu sync.Mutex

func readSchedule(stateDir string) (schedule, error) {
	empty := schedule{Version: 1, Known: map[string][]string{}}
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return empty, err
	}
	defer root.Close()
	info, err := root.Lstat(scheduleFile)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxScheduleBytes {
		return empty, errors.New("invalid run schedule")
	}
	data, err := root.ReadFile(scheduleFile)
	if err != nil {
		return empty, err
	}
	var saved schedule
	if json.Unmarshal(data, &saved) != nil || saved.Version != 1 {
		return empty, errors.New("invalid run schedule")
	}
	if saved.Known == nil {
		saved.Known = map[string][]string{}
	}
	return saved, nil
}

func writeSchedule(stateDir string, s schedule) error {
	s.Version = 1
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(data) > maxScheduleBytes {
		return errors.New("run schedule exceeds its size limit")
	}
	return writeStateFile(stateDir, scheduleFile, data)
}

// writeStateFile replaces a file in the state directory.
func writeStateFile(stateDir, file string, data []byte) error {
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return err
	}
	defer root.Close()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	name := "." + file + "-" + hex.EncodeToString(random[:]) + ".tmp"
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return root.Rename(name, file)
}

// recordRun saves what a finished download run read. A full run replaces the
// known items of each library it read; a run for new items adds to them. Items
// that could not be read are not in read, so the next run for new items tries
// them again; state says what a full run
// found of each library beside the items it read.
func recordRun(cfg Config, full bool, read map[string][]string, state map[string]listed, libs []string) error {
	scheduleMu.Lock()
	defer scheduleMu.Unlock()
	saved, err := readSchedule(cfg.StateDir)
	if err != nil {
		saved = schedule{Known: map[string][]string{}}
	}
	if full {
		saved.LastFullRun = time.Now().UTC()
		saved.Settings = cfg.fingerprint()
		known, listings := map[string][]string{}, map[string]listed{}
		for _, id := range libs {
			if ids, ok := read[id]; ok {
				known[id] = ids
				listings[id] = state[id]
			} else if ids, ok := saved.Known[id]; ok {
				known[id] = ids
				if l, ok := saved.Listed[id]; ok {
					listings[id] = l
				}
			}
		}
		saved.Known, saved.Listed = known, listings
	} else {
		for id, ids := range read {
			seen := map[string]bool{}
			for _, v := range saved.Known[id] {
				seen[v] = true
			}
			for _, v := range ids {
				if !seen[v] {
					seen[v] = true
					saved.Known[id] = append(saved.Known[id], v)
				}
			}
			if l, ok := saved.Listed[id]; ok {
				l.Due = false
				if l.Early {
					l.Again = append(l.Again, ids...)
				}
				l.Unread = slices.DeleteFunc(l.Unread, func(v string) bool { return seen[v] })
				saved.Listed[id] = l
			}
		}
	}
	return writeSchedule(cfg.StateDir, saved)
}

// recordListing saves what listings after a scan found, so that an item
// stays unread until a run reads it, even when that run fails or is stopped.
// scans holds the scans noted before the listings of the libraries that need
// no other look; later ones still count.
func recordListing(cfg Config, found map[string]listed, scans map[string]int) error {
	scheduleMu.Lock()
	defer scheduleMu.Unlock()
	saved, err := readSchedule(cfg.StateDir)
	if err != nil {
		return err
	}
	changed := false
	for id, n := range scans {
		if n > 0 && saved.Scans[id] == n {
			delete(saved.Scans, id)
			changed = true
		}
	}
	for id, l := range found {
		if old, ok := saved.Listed[id]; ok && old.equal(l) {
			continue
		}
		// Items to read again are not known until a run has read them.
		if unread := idSet(l.Unread); len(unread) > 0 {
			saved.Known[id] = slices.DeleteFunc(saved.Known[id], func(v string) bool { return unread[v] })
		}
		if saved.Listed == nil {
			saved.Listed = map[string]listed{}
		}
		saved.Listed[id] = l
		changed = true
	}
	if !changed {
		return nil
	}
	return writeSchedule(cfg.StateDir, saved)
}

// recordRemoval saves that a scan found files missing from a library.
func recordRemoval(cfg Config, library string) error {
	scheduleMu.Lock()
	defer scheduleMu.Unlock()
	saved, err := readSchedule(cfg.StateDir)
	if err != nil {
		return err
	}
	if saved.Removals == nil {
		saved.Removals = map[string]int{}
	}
	saved.Removals[library]++
	return writeSchedule(cfg.StateDir, saved)
}

// recordScan saves that a library waits for a look.
func recordScan(cfg Config, library string) error {
	scheduleMu.Lock()
	defer scheduleMu.Unlock()
	saved, err := readSchedule(cfg.StateDir)
	if err != nil {
		return err
	}
	if saved.Scans == nil {
		saved.Scans = map[string]int{}
	}
	saved.Scans[library]++
	return writeSchedule(cfg.StateDir, saved)
}

// activate turns on automatic runs. Silo's first task, event or page request
// calls it, once per process. Being configured is not enough: for Check
// Connection, Silo configures a temporary plugin process with unsaved settings
// and stops it again, and that process must not start a run. Silo follows
// every other start with one of those requests.
func (s *Server) activate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		return
	}
	s.active = true
	s.automateLocked()
}

// automateLocked starts the automate loop with the current settings in place
// of the previous one, once the plugin is active and configured. The caller
// holds s.mu.
func (s *Server) automateLocked() {
	if s.stopAuto != nil {
		s.stopAuto()
		s.stopAuto = nil
	}
	if !s.auto || !s.active || s.general == nil {
		return
	}
	ctx, cancel := context.WithCancel(s.jobCtx)
	s.stopAuto = cancel
	s.loops++
	go s.automate(ctx, s.cfg)
}

// automate checks hourly whether a full run is due, starting shortly after
// the plugin is active and configured. When none is, it first looks for the
// new items an earlier process did not get to. It stops when ctx ends.
func (s *Server) automate(ctx context.Context, cfg Config) {
	wait := s.startDelay
	for first := true; ; first = false {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = scheduleCheck
		saved, err := readSchedule(cfg.StateDir)
		if err != nil {
			s.log.Warn("run schedule unreadable; starting a full run", "error", err)
		}
		if err != nil || saved.Settings != cfg.fingerprint() || time.Since(saved.LastFullRun) >= fullRunInterval {
			s.log.Info("starting automatic run")
			s.start("sync", nil, false)
		} else if first {
			s.lookFor(ctx, saved.pending())
		}
	}
}

// Library scan events. Since Silo-Server/silo-server#3547 (2026-11-18) Silo
// delivers only the events in the SDK's event catalog, and its scans announce
// themselves to plugins as catalog.library.changed. Earlier hosts delivered
// their internal scan_complete instead and may deliver both; newer ones skip
// the scan_complete subscription.
const (
	eventLibraryChanged = "catalog.library.changed"
	eventScanComplete   = "scan_complete"
)

// HandleEvent receives Silo's library scan events. Silo publishes one per
// scanned library folder, including the scans the plugin requests itself, so
// events only note the library; a run follows once scans settle.
func (s *Server) HandleEvent(_ context.Context, req *pluginv1.HandleEventRequest) (*pluginv1.HandleEventResponse, error) {
	s.activate()
	switch req.GetEventName() {
	case eventLibraryChanged, eventScanComplete:
		id := eventLibrary(req.GetPayload())
		if id != "" && missingFiles(req.GetPayload()) {
			s.noteRemoval(id)
		}
		if noNewItems(req.GetPayload()) {
			return &pluginv1.HandleEventResponse{}, nil
		}
		if id != "" {
			s.log.Debug("library scan finished", "library", id, "event", req.GetEventName())
			s.noteScan(id)
		}
	}
	return &pluginv1.HandleEventResponse{}, nil
}

// eventLibrary reads the library ID of a scan event. catalog.library.changed
// carries it as {"library_id": "12"}, a number on hosts before
// Silo-Server/silo-server#4559. scan_complete sends the ID as the event's bare
// payload, which reaches plugins as {"raw": "12"}.
func eventLibrary(p *structpb.Struct) string {
	for _, key := range []string{"raw", "library_id"} {
		switch v := p.GetFields()[key].GetKind().(type) {
		case *structpb.Value_StringValue:
			return strings.TrimSpace(v.StringValue)
		case *structpb.Value_NumberValue:
			return strconv.FormatInt(int64(v.NumberValue), 10)
		}
	}
	return ""
}

// noNewItems reports whether a catalog.library.changed payload says the
// change added no items, as metadata edits and removals do. A run for new
// items has nothing to do then. Payloads without the count still count.
func noNewItems(p *structpb.Struct) bool {
	v, ok := p.GetFields()["new"].GetKind().(*structpb.Value_NumberValue)
	return ok && v.NumberValue <= 0
}

// missingFiles reports whether a catalog.library.changed payload says the
// scan found files missing. An item without files left the library.
func missingFiles(p *structpb.Struct) bool {
	return p.GetFields()["missing"].GetNumberValue() > 0
}

// noteRemoval makes the library's next listing a whole one. It starts none:
// what is gone matters only once something new is looked for.
func (s *Server) noteRemoval(library string) {
	s.mu.RLock()
	cfg, ok := s.cfg, s.auto && s.general != nil
	s.mu.RUnlock()
	if !ok {
		return
	}
	if err := recordRemoval(cfg, library); err != nil {
		s.log.Warn("cannot save the run schedule after a scan", "error", err)
	}
}

// maxScanWait is how long, in scanDelays, a look waits for scans to settle. An
// import can send events less than a scanDelay apart for hours. After a look
// that failed, events bring the next one forward less.
const (
	maxScanWait       = 2
	maxScanWaitFailed = 8
)

// noteScan plans a look for the new items of a library, scanDelay after the
// last scan and at most maxScanWait after the first one.
func (s *Server) noteScan(library string) {
	s.mu.RLock()
	cfg, ok, first := s.cfg, s.auto && s.general != nil, !s.scanned[library]
	s.mu.RUnlock()
	if !ok {
		return
	}
	// Saved before the look is planned, so that the look finds it, and once
	// for all scans until then.
	if first {
		if err := recordScan(cfg, library); err != nil {
			s.log.Warn("cannot save the run schedule after a scan", "error", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.general == nil {
		return
	}
	s.scanned[library] = true
	s.lastScan = time.Now()
	// Stopping the jobs drops the timer, and with it the planned look.
	if s.lookBy.IsZero() || s.scanTimer == nil {
		most := time.Duration(maxScanWait)
		if s.lookFailed {
			most = maxScanWaitFailed
		}
		s.lookBy = s.lastScan.Add(most * s.scanDelay)
	}
	wait := s.scanDelay
	// Each run may download max_downloads themes, so with that limit an import
	// still gets one run.
	if s.cfg.MaxDownloads == 0 {
		wait = min(wait, s.lookBy.Sub(s.lastScan))
	}
	s.lookLocked(wait)
}

// lookFor plans a look at libraries without a new scan, unless one is planned.
func (s *Server) lookFor(ctx context.Context, libraries []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || len(libraries) == 0 {
		return
	}
	for _, id := range libraries {
		s.scanned[id] = true
	}
	if s.lookBy.IsZero() {
		s.lookLocked(s.scanDelay)
	}
}

// lookLocked looks for new items after wait, in place of any look already
// planned. The caller holds s.mu.
func (s *Server) lookLocked(wait time.Duration) {
	if s.scanTimer != nil {
		s.scanTimer.Stop()
	}
	ctx := s.jobCtx
	s.scanTimer = time.AfterFunc(wait, func() { s.runNewItems(ctx) })
}

// lookRetryWaits are the waits, in scanDelays, before looks that no scan asked
// for, after failed ones. With a minute for each look, they end within 30
// minutes of the scan, since Silo stops a plugin that is idle for that long.
var lookRetryWaits = [...]time.Duration{5, 8, 8}

// lookAgain keeps libraries that could not be listed for a later look: with
// the one a newer scan already planned, or after 5 minutes, then 8 and 8.
// After that they wait for the next scan, or the daily full run.
func (s *Server) lookAgain(ctx context.Context, libraries map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	s.lookFailed = len(libraries) > 0
	if !s.lookFailed {
		s.lookRetries = 0
		return
	}
	for id := range libraries {
		s.scanned[id] = true
	}
	s.lookBy = time.Time{}
	// While scans keep coming in, the look after the last one is still to come.
	if s.scanTimer != nil && s.scanTimer.Stop() || time.Since(s.lastScan) < s.scanDelay {
		s.lookLocked(s.scanDelay)
	} else if s.lookRetries < len(lookRetryWaits) {
		s.lookLocked(lookRetryWaits[s.lookRetries] * s.scanDelay)
		s.lookRetries++
	}
}

// runNewItems starts a run for the items of the scanned libraries that the
// last run did not see. Without a current full run it starts a full run.
func (s *Server) runNewItems(ctx context.Context) {
	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.lookBy = time.Time{}
	if len(s.jobs) > 0 || s.looking {
		// The scans a run requests for its own themes cause most events.
		// What it reads is saved when it ends, so look once after that.
		s.lookLocked(s.scanDelay)
		s.mu.Unlock()
		return
	}
	s.looking = true
	early := time.Since(s.lastScan) < s.scanDelay
	scanned := s.scanned
	s.scanned = map[string]bool{}
	cfg, api := s.cfg, s.client
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.looking = false
		s.mu.Unlock()
	}()
	if api == nil {
		return
	}
	saved, err := readSchedule(cfg.StateDir)
	if err != nil || saved.LastFullRun.IsZero() || saved.Settings != cfg.fingerprint() {
		s.start("sync", nil, false)
		return
	}
	libs, err := api.Libraries(ctx)
	if err != nil {
		s.log.Warn("cannot list libraries after a scan", "error", err)
		s.lookAgain(ctx, scanned)
		return
	}
	only, found, failed := map[string][]string{}, map[string]listed{}, map[string]bool{}
	var unsettled []string
	for _, lib := range libs {
		if !scanned[lib.ID] || !lib.Enabled || !cfg.selected(lib) {
			continue
		}
		last := saved.Listed[lib.ID]
		if !early && len(last.Again) > 0 {
			s.readAgain(saved, lib)
		}
		l, err := listNew(ctx, api, lib, saved)
		if err != nil {
			s.log.Warn("cannot list library items after a scan", "library", lib.Name, "error", err)
			failed[lib.ID] = true
			continue
		}
		l.Due, l.Early = len(l.Unread) > 0, early
		if early {
			l.Again = last.Again
			if l.Due || len(l.Again) > 0 {
				unsettled = append(unsettled, lib.ID)
			}
		}
		found[lib.ID] = l
		if l.Due {
			only[lib.ID] = l.Unread
		}
	}
	s.lookAgain(ctx, failed)
	s.lookFor(ctx, unsettled)
	maps.DeleteFunc(saved.Scans, func(id string, _ int) bool { return !scanned[id] || failed[id] })
	if err := recordListing(cfg, found, saved.Scans); err != nil {
		s.log.Warn("cannot save the run schedule after a scan", "error", err)
	}
	if len(only) > 0 {
		s.log.Info("starting a run for new items", "libraries", len(only))
		s.start("sync", only, false)
	}
}

// readAgain makes the items read while scans were coming in unread ones for the
// listing that follows. A movie whose theme is saved needs nothing more.
func (s *Server) readAgain(saved schedule, lib siloapi.Library) {
	s.mu.RLock()
	general := s.general
	s.mu.RUnlock()
	l := saved.Listed[lib.ID]
	again := map[string]bool{}
	for _, id := range l.Again {
		if lib.Type != "movies" && lib.Type != "movie" || !managesItem(general, id) {
			again[id] = true
			l.Unread = append(l.Unread, id)
		}
	}
	saved.Listed[lib.ID] = l
	saved.Known[lib.ID] = slices.DeleteFunc(saved.Known[lib.ID], func(id string) bool { return again[id] })
}

// maxShortListings is how many listings in a row may stop early. An item they
// all miss is then found without waiting for the daily full run.
const maxShortListings = 10

// listNew lists the items of a library that no run has read. It reads the
// last added first and stops as soon as it has accounted for every item, so
// a few new items cost one page and not the whole library. It has when
//   - the known items still there and the others it found add up to Silo's
//     exact total;
//   - it saw every item an earlier listing left unread, which may be old.
//     Without this, a removed item could make up for one in the total;
//   - no scan reported missing files since the last listing. An item whose
//     files return keeps its old date, and a removed item would hide it too.
//     Some items leave without being counted as missing: a renamed file that
//     Silo takes for another title, a deleted file it scanned on its own, and
//     items an administrator merges, splits or deletes;
//   - fewer than maxShortListings stopped early in a row, for those cases;
//   - the page ends with a known item, so newer items do not continue on the
//     next page.
//
// Otherwise it lists the whole library, which also finds the known items that
// are gone.
func listNew(ctx context.Context, api *siloapi.Client, lib siloapi.Library, saved schedule) (listed, error) {
	known := idSet(saved.Known[lib.ID])
	last, ok := saved.Listed[lib.ID]
	ok = ok && last.Removals == saved.Removals[lib.ID] && last.Short < maxShortListings
	unread, gone := idSet(last.Unread), idSet(last.Gone)
	var ids []string
	var all bool
	var err error
	if ok {
		counted := len(known) - len(gone)
		ids, all, err = api.NewestItemIDs(ctx, lib, func(page []string, total int) bool {
			for _, id := range page {
				delete(unread, id)
				if !known[id] || gone[id] {
					counted++
				}
			}
			return counted == total && len(unread) == 0 && len(page) > 0 && known[page[len(page)-1]]
		})
	} else {
		ids, err = api.ItemIDs(ctx, lib)
		all = true
	}
	if err != nil {
		return listed{}, err
	}
	now := listed{Removals: saved.Removals[lib.ID]}
	if !all {
		now.Short = last.Short + 1
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !known[id] && !seen[id] {
			now.Unread = append(now.Unread, id)
		}
		seen[id] = true
	}
	for _, id := range saved.Known[lib.ID] {
		if !seen[id] && (all || gone[id]) {
			now.Gone = append(now.Gone, id)
		}
	}
	return now, nil
}

func idSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}
