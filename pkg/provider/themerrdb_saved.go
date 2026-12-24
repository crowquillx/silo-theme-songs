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
)

// Most answers do not change from one daily run to the next, so ThemerrDB is
// not asked for each of them again:
//
//   - A theme URL is saved and asked for again about once a week, on a day
//     that depends on its ID, so the rechecks spread over the week.
//   - ThemerrDB publishes an index of every movie and every series it has. A
//     run with many IDs to ask about reads it at most once a day, and IDs it
//     does not list have no theme.
//   - When ThemerrDB stops answering, the run stops asking and goes on with
//     what is saved.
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

	// indexDue is how many IDs without a saved URL a run must have before it
	// reads the index, which is as large as about this many single answers.
	indexDue        = 40
	maxIndexBytes   = 8 << 20
	maxIndexEntries = 200000
	// minIndexEntries is far below what either index holds (2,567 series and
	// 5,424 movies in December 2026). Anything shorter is not the real index.
	minIndexEntries = 500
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
	due        map[Kind]int
	indexTried map[Kind]bool
	// probeAt is set after a failed lookup. Until then nothing is asked; the
	// next lookup after it decides whether ThemerrDB is down for this run.
	probeAt time.Time
	down    bool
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
// unknown IDs tells the next one whether to read the index at once.
func (d *ThemerrDB) BeginRun(full bool) {
	s := &d.saved
	s.mu.Lock()
	defer s.mu.Unlock()
	s.full, s.due, s.indexTried = full, nil, nil
	s.probeAt, s.down = time.Time{}, false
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

// Down reports whether the current run stopped asking ThemerrDB.
func (d *ThemerrDB) Down() bool {
	d.saved.mu.Lock()
	defer d.saved.mu.Unlock()
	return d.saved.down
}

// Expire makes the next lookup of a saved URL ask ThemerrDB again. It returns
// false when the URL is not saved or was checked only hours ago.
func (d *ThemerrDB) Expire(kind Kind, tmdbID string) bool {
	s := &d.saved
	s.mu.Lock()
	defer s.mu.Unlock()
	key := dbKey(kind, tmdbID)
	u, ok := s.URLs[key]
	if !ok || age(u.Checked) < runAge {
		return false
	}
	u.Checked = time.Now().Add(-recheckAge).Unix()
	s.URLs[key], s.dirty = u, true
	return true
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
// otherwise.
func (d *ThemerrDB) lookupSaved(ctx context.Context, kind Kind, tmdbID string) (string, error) {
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
	if ok && !d.recheck(known, id) {
		return known.URL, nil
	}
	// The index only helps with IDs that have no saved URL. The others are
	// asked for even when it does not list them, so an incomplete index
	// cannot hide a theme that is in use.
	if !ok {
		if s.due == nil {
			s.due = map[Kind]int{}
		}
		s.due[kind]++
		if entry, ok := d.cached(kind, tmdbID); ok {
			return entry.answer()
		}
		if d.readIndex(ctx, kind) && !s.index(kind).lists(id) {
			return "", &Error{Absent, "themerrdb"}
		}
	}
	// unanswered is the best answer without ThemerrDB.
	unanswered := func(err error) (string, error) {
		if ok {
			return known.URL, nil
		}
		if idx := s.index(kind); age(idx.Fetched) < recheckAge && !idx.lists(id) {
			return "", &Error{Absent, "themerrdb"}
		}
		return "", err
	}
	if s.down || ok && time.Now().Before(s.probeAt) {
		return unanswered(&Error{Transient, "themerrdb"})
	}
	if !s.probeAt.IsZero() {
		timer := time.NewTimer(time.Until(s.probeAt))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	value, err := d.ask(ctx, kind, tmdbID)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if unreachable(err) {
		d.failed()
		return unanswered(err)
	}
	s.probeAt = time.Time{}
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

// failed notes that ThemerrDB did not answer. After the second time in a row
// the rest of the run does not ask. The pause before the second attempt lets
// a short interruption pass, and covers the cooldown after an HTTP 429
// without a Retry-After header.
func (d *ThemerrDB) failed() {
	s := &d.saved
	if !s.probeAt.IsZero() {
		s.down = true
		return
	}
	delay := d.ProbeDelay
	if delay <= 0 {
		delay = time.Minute
	}
	s.probeAt = time.Now().Add(delay)
}

// readIndex reports whether a current index is at hand, reading a new one
// when the run has enough unknown IDs. Without one, they are asked for one by
// one.
func (d *ThemerrDB) readIndex(ctx context.Context, kind Kind) bool {
	s := &d.saved
	idx := s.index(kind)
	if age(idx.Fetched) < dayAge {
		return true
	}
	many := s.due[kind] > indexDue || s.full && idx.Due >= indexDue
	if !many || s.down || !s.probeAt.IsZero() || s.indexTried[kind] || age(idx.Refused) < dayAge {
		return false
	}
	if s.indexTried == nil {
		s.indexTried = map[Kind]bool{}
	}
	s.indexTried[kind] = true
	ids, err := d.askIndex(ctx, kind)
	if ctx.Err() != nil {
		return false
	}
	if unreachable(err) {
		d.failed()
		return false
	}
	s.dirty = true
	// An index that lost a fifth of its entries is more likely broken than
	// right. A real change is accepted once the old index is a week old.
	if err != nil || age(idx.Fetched) < recheckAge && len(ids) < len(idx.IDs)/5*4 {
		idx.Refused = time.Now().Unix()
		return false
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
