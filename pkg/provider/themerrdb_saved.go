package provider

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

// Most answers do not change from one daily run to the next, so ThemerrDB is
// not asked for each of them again:
//
//   - A theme URL is saved and asked for again about once a week, on a day
//     that depends on its ID, so the rechecks spread over the week.
//   - ThemerrDB publishes an index of every movie and every series it has. A
//     run with many IDs to ask about reads it at most once a day, and IDs it
//     does not list have no theme.
//   - When ThemerrDB stops answering, the run asks again after growing pauses
//     and in between goes on with what is saved.
const (
	savedFile     = "themerrdb.json"
	maxSavedBytes = 8 << 20
	maxSavedURLs  = 20000 // more than twice what ThemerrDB holds in total
	savedURLAge   = 30 * 24 * time.Hour
	saveInterval  = time.Minute

	recheckAge = 7 * 24 * time.Hour
	// dayAge is a little under a day, so a daily run that gets to an answer
	// sooner than the day before still renews it.
	dayAge = 22 * time.Hour
	// runAge matches the default PositiveTTL.
	runAge = 6 * time.Hour
	// freshAge lets a run someone starts reuse the index of the one before,
	// such as a preview.
	freshAge = 5 * time.Minute

	// indexDue is how many IDs without a saved URL a run must have before it
	// reads the index, which is as large as about this many single answers.
	indexDue        = 40
	maxIndexBytes   = 8 << 20
	maxIndexEntries = 200000
	// minIndexEntries is far below what either index holds (2,567 series and
	// 5,424 movies in December 2026). Anything shorter is not the real index.
	minIndexEntries = 500

	defaultProbeDelay = 15 * time.Second
	// maxProbeDelay and maxProbeWait are multiples of the first pause. A run
	// waits out pauses of 1, 2, 4 and 8, under four minutes in all. After
	// that it only asks when a pause has passed during other work.
	maxProbeDelay = 60 // 15 minutes
	maxProbeWait  = 15
)

type savedURL struct {
	URL     string `json:"url"`
	Checked int64  `json:"checked"` // Unix seconds
}

type savedIndex struct {
	Fetched int64 `json:"fetched"`
	// Refused is when an index was last missing or not believable. It is not
	// read again that day.
	Refused int64   `json:"refused,omitempty"`
	IDs     []int64 `json:"ids"` // sorted
	// Due is how many IDs without a saved URL the last full run had.
	Due int `json:"due"`
}

type savedState struct {
	Version int                  `json:"version"`
	Indexes map[Kind]*savedIndex `json:"indexes"`
	URLs    map[string]savedURL  `json:"urls"` // by dbKey
}

// savedAnswers is the state of lookupSaved. Its lock is held for a whole
// lookup, since runs look items up one at a time.
type savedAnswers struct {
	mu       sync.Mutex
	loaded   bool
	dirty    bool
	lastSave time.Time
	savedState

	// The rest belongs to the current run.
	full       bool
	fresh      bool
	due        map[Kind]int
	indexTries map[Kind]int
	// probeAt is set while ThemerrDB does not answer or asks for a pause.
	// Nothing is asked before then.
	probeAt  time.Time
	failures int           // lookups that failed in a row
	waited   time.Duration // spent waiting for probeAt in this run
	missed   bool          // some ID got no current answer
}

// ValidTMDB reports whether an ID can be looked up.
func ValidTMDB(id string) bool { return numericID.MatchString(id) }

func age(unix int64) time.Duration {
	if d := time.Since(time.Unix(unix, 0)); d >= 0 {
		return d
	}
	// Saved in the future: the clock was wrong, so do not trust it.
	return 1<<63 - 1
}

// BeginRun starts a run. full marks one over every item, whose number of
// unknown IDs tells the next one whether to read the index at once. fresh
// marks a run someone started and expects to find a theme just added.
func (d *ThemerrDB) BeginRun(full, fresh bool) {
	s := &d.saved
	s.mu.Lock()
	defer s.mu.Unlock()
	s.full, s.fresh, s.due, s.indexTries = full, fresh, nil, nil
	s.probeAt, s.failures, s.waited, s.missed = time.Time{}, 0, 0, false
}

// EndRun saves what the run learned.
func (d *ThemerrDB) EndRun(complete bool) error {
	s := &d.saved
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.StateDir == "" {
		return nil
	}
	d.load()
	if s.full {
		for _, kind := range []Kind{Movie, TV} {
			// A run cut short did not count every ID.
			if idx := s.index(kind); s.due[kind] > idx.Due || complete && s.due[kind] != idx.Due {
				idx.Due, s.dirty = s.due[kind], true
			}
		}
	}
	return d.save()
}

// Missed reports whether ThemerrDB failed to answer a lookup of the current
// run.
func (d *ThemerrDB) Missed() bool {
	d.saved.mu.Lock()
	defer d.saved.mu.Unlock()
	return d.saved.missed
}

// Confirm returns the current URL of a theme about to be downloaded. A saved
// one that is hours old is looked up again, and it is an error when ThemerrDB
// does not answer: a theme downloaded from a replaced link would be reported
// as changed on every later run.
func (d *ThemerrDB) Confirm(ctx context.Context, kind Kind, tmdbID string) (string, error) {
	if d.StateDir == "" {
		return d.Lookup(ctx, kind, tmdbID)
	}
	return d.lookupSaved(ctx, kind, tmdbID, true)
}

func (s *savedAnswers) index(kind Kind) *savedIndex {
	if s.Indexes[kind] == nil {
		s.Indexes[kind] = &savedIndex{}
	}
	return s.Indexes[kind]
}

func (i *savedIndex) lists(id int64) bool {
	_, found := slices.BinarySearch(i.IDs, id)
	return found
}

// recheck reports whether a saved URL is old enough to ask for again.
func (d *ThemerrDB) recheck(u savedURL, id int64) bool {
	old := age(u.Checked)
	if d.RecheckEveryRun {
		return old >= runAge
	}
	day := time.Now().Unix() / (24 * 60 * 60)
	return old >= recheckAge || old >= dayAge && (day+id)%7 == 0
}

// lookupSaved answers from the saved state where it can and asks ThemerrDB
// otherwise. confirm accepts a saved URL only if it is hours old at most.
func (d *ThemerrDB) lookupSaved(ctx context.Context, kind Kind, tmdbID string, confirm bool) (string, error) {
	id, err := strconv.ParseInt(tmdbID, 10, 64)
	if err != nil {
		return "", &Error{MissingID, "themerrdb"}
	}
	s := &d.saved
	s.mu.Lock()
	defer s.mu.Unlock()
	d.load()
	key := dbKey(kind, tmdbID)
	known, ok := s.URLs[key]
	if ok && (confirm && age(known.Checked) < runAge || !confirm && !d.recheck(known, id)) {
		return known.URL, nil
	}
	if err := d.observeCooldown(); err != nil {
		return "", err
	}
	// The index only helps with IDs that have no saved URL. The others are
	// asked for even when it does not list them, so an incomplete index
	// cannot hide a theme that is in use.
	if !ok {
		if s.due == nil {
			s.due = map[Kind]int{}
		}
		s.due[kind]++
		// Someone who just added a theme expects a fresh run to find it.
		if entry, ok := d.cached(kind, tmdbID); ok && !(s.fresh && entry.code == Absent && time.Since(entry.asked) > freshAge) {
			return entry.answer()
		}
		if d.readIndex(ctx, kind) && !s.index(kind).lists(id) {
			return "", &Error{Absent, "themerrdb"}
		}
	}
	// unanswered is the best answer without ThemerrDB.
	unanswered := func(err error) (string, error) {
		s.missed = true
		if ok && !confirm {
			return known.URL, nil
		}
		if idx := s.index(kind); !ok && age(idx.Fetched) < recheckAge && !idx.lists(id) {
			return "", &Error{Absent, "themerrdb"}
		}
		return "", err
	}
	ready, err := d.waitForProbe(ctx, !ok || confirm)
	if err != nil {
		return "", err
	}
	if !ready {
		return unanswered(&Error{Transient, "themerrdb"})
	}
	value, err := d.ask(ctx, kind, tmdbID)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if unreachable(err) {
		d.failed()
		return unanswered(err)
	}
	s.probeAt, s.failures = time.Time{}, 0
	switch {
	case err == nil && themeURL(value):
		s.URLs[key], s.dirty = savedURL{URL: value, Checked: time.Now().Unix()}, true
	case err == nil || IsCode(err, Absent):
		// The caller reports a URL it cannot use, so it is not worth keeping.
		if ok {
			delete(s.URLs, key)
			s.dirty = true
		}
	default:
		return unanswered(err)
	}
	if time.Since(s.lastSave) >= saveInterval {
		// A long run may be stopped at any time. EndRun reports a failure.
		_ = d.save()
	}
	return value, err
}

// unreachable reports whether a lookup failed because ThemerrDB did not
// answer, not because of what it answered.
func unreachable(err error) bool {
	return IsCode(err, Transient) || errors.Is(err, context.DeadlineExceeded)
}

func (d *ThemerrDB) probeDelay() time.Duration {
	if d.ProbeDelay > 0 {
		return d.ProbeDelay
	}
	return defaultProbeDelay
}

// failed puts off further requests after ThemerrDB did not answer one.
func (d *ThemerrDB) failed() {
	s := &d.saved
	s.probeAt = time.Now().Add(d.probeDelay() * time.Duration(min(maxProbeDelay, 1<<min(s.failures, 10))))
	s.failures++
}

// observeCooldown puts off requests until a pause ThemerrDB asked for is over.
// That is not a failure, and a lookup started earlier would only time out.
func (d *ThemerrDB) observeCooldown() error {
	u, _, err := d.endpoint("")
	if err != nil {
		return err
	}
	s := &d.saved
	if next := ratelimit.Next(u); time.Until(next) > ratelimit.ExternalInterval && next.After(s.probeAt) {
		s.probeAt = next
	}
	return nil
}

// waitForProbe reports whether ThemerrDB may be asked now. With wait set it
// waits for that, as long as the run has not waited too much already.
func (d *ThemerrDB) waitForProbe(ctx context.Context, wait bool) (bool, error) {
	s := &d.saved
	// Reading the index may have started a cooldown.
	if err := d.observeCooldown(); err != nil {
		return false, err
	}
	pause := time.Until(s.probeAt)
	if pause <= 0 {
		return true, nil
	}
	if !wait || s.waited+pause > maxProbeWait*d.probeDelay() {
		return false, nil
	}
	s.waited += pause
	timer := time.NewTimer(pause)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		return true, nil
	}
}

// readIndex reports whether a current index is at hand, reading a new one
// when the run has enough unknown IDs. Without one, they are asked for one by
// one.
func (d *ThemerrDB) readIndex(ctx context.Context, kind Kind) bool {
	s := &d.saved
	idx := s.index(kind)
	current := age(idx.Fetched) < dayAge
	// A full run does not rely on the index another run read long before it,
	// or a new theme could stay hidden from two daily runs.
	usable := runAge
	if s.fresh {
		usable = freshAge
	}
	if age(idx.Fetched) < usable || current && !s.full {
		return true
	}
	if many := s.due[kind] > indexDue || s.full && idx.Due >= indexDue; !many {
		return false
	}
	// Two tries, so an index that never answers does not cost every lookup
	// its timeout.
	if !s.probeAt.IsZero() || s.indexTries[kind] >= 2 || age(idx.Refused) < dayAge {
		return current
	}
	if s.indexTries == nil {
		s.indexTries = map[Kind]int{}
	}
	s.indexTries[kind]++
	ids, err := d.askIndex(ctx, kind)
	if ctx.Err() != nil {
		return false
	}
	if unreachable(err) {
		d.failed()
		return current
	}
	s.dirty = true
	// An index that lost a fifth of its entries is more likely broken than
	// right. A real change is accepted once the old index is a week old.
	if err != nil || age(idx.Fetched) < recheckAge && len(ids) < len(idx.IDs)/5*4 {
		idx.Refused = time.Now().Unix()
		return current
	}
	idx.IDs, idx.Fetched, idx.Refused = ids, time.Now().Unix(), 0
	return true
}

// askIndex downloads the sorted IDs of every theme ThemerrDB has of a kind.
func (d *ThemerrDB) askIndex(ctx context.Context, kind Kind) ([]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	u, client, err := d.endpoint("assets/search/" + dbFolder(kind) + ".json")
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(dbRequest(ctx, u))
	if err != nil {
		return nil, &Error{Transient, "themerrdb index"}
	}
	defer resp.Body.Close()
	data, code := readDBResponse(resp, maxIndexBytes)
	if code != "" {
		return nil, &Error{code, "themerrdb index"}
	}
	var rows []struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(data, &rows) != nil {
		return nil, &Error{Malformed, "themerrdb index"}
	}
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if !validIndex(ids) {
		return nil, &Error{Malformed, "themerrdb index"}
	}
	return ids, nil
}

func validIndex(sorted []int64) bool {
	return len(sorted) >= minIndexEntries && len(sorted) <= maxIndexEntries && sorted[0] > 0
}

// themeURL reports whether a ThemerrDB URL is one the resolver accepts.
func themeURL(raw string) bool {
	u, err := safeURL(raw)
	return err == nil && isYouTube(u.Hostname()) && validVideoURL(u)
}

var savedKey = regexp.MustCompile(`^(tv|movie)/[1-9][0-9]{0,11}$`)

// load reads the saved state once. A missing or damaged file only costs the
// lookups it would have saved, so it is replaced without an error.
func (d *ThemerrDB) load() {
	s := &d.saved
	if s.loaded {
		return
	}
	s.loaded, s.lastSave = true, time.Now()
	s.savedState = readSaved(d.StateDir)
	if s.Indexes == nil {
		s.Indexes = map[Kind]*savedIndex{}
	}
	if s.URLs == nil {
		s.URLs = map[string]savedURL{}
	}
	maps.DeleteFunc(s.URLs, func(key string, u savedURL) bool { return !savedKey.MatchString(key) || !themeURL(u.URL) })
	for _, idx := range s.Indexes {
		if idx != nil && (!slices.IsSorted(idx.IDs) || !validIndex(idx.IDs)) {
			idx.IDs, idx.Fetched = nil, 0
		}
	}
}

func readSaved(dir string) savedState {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return savedState{}
	}
	defer root.Close()
	info, err := root.Lstat(savedFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSavedBytes {
		return savedState{}
	}
	data, err := root.ReadFile(savedFile)
	var saved savedState
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Version != 1 {
		return savedState{}
	}
	return saved
}

// save writes the state if it changed, without URLs nobody asked about for a
// month, such as those of items no longer in the library.
func (d *ThemerrDB) save() error {
	s := &d.saved
	if !s.dirty {
		return nil
	}
	s.lastSave = time.Now()
	maps.DeleteFunc(s.URLs, func(_ string, u savedURL) bool { return age(u.Checked) > savedURLAge })
	if extra := len(s.URLs) - maxSavedURLs; extra > 0 {
		keys := slices.SortedFunc(maps.Keys(s.URLs), func(a, b string) int { return cmp.Compare(s.URLs[a].Checked, s.URLs[b].Checked) })
		for _, key := range keys[:extra] {
			delete(s.URLs, key)
		}
	}
	s.Version = 1
	data, err := json.Marshal(s.savedState)
	if err != nil {
		return err
	}
	if len(data) > maxSavedBytes {
		return errors.New("saved ThemerrDB answers exceed their size limit")
	}
	if err := writeSaved(d.StateDir, data); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func writeSaved(dir string, data []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	name := ".themerrdb-" + hex.EncodeToString(random[:]) + ".tmp"
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return root.Rename(name, savedFile)
}
