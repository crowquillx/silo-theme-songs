package pluginapp

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/provider"
)

// Asking YouTube for a video that was removed or is private takes about 25
// seconds, mostly deliberate pauses, and the answer rarely changes. So its link
// is remembered, and scheduled runs try it again after 1 day, then 2, 4, 8, 16
// and 30. Only YouTube's own word counts; see provider.GoneError.
//
// The links have a small file of their own: losing it only costs another try,
// and versions without it read the same state.
const (
	deadLinksFile     = "dead-links.json"
	maxDeadLinksBytes = 4 << 20
	maxDeadLinks      = 20000 // more than twice what ThemerrDB holds in total
	maxDeadDays       = 30
	// deadLinkSlack makes up for a daily run that gets to a link sooner than
	// the run that saved it.
	deadLinkSlack = 2 * time.Hour
	// deadLinkAge is when a link no run has tried again is dropped, such as
	// one that was replaced or whose item left the library.
	deadLinkAge       = 60 * 24 * time.Hour
	deadLinkSaveEvery = time.Minute
)

type deadLink struct {
	Tried int64 `json:"tried"` // Unix seconds
	Days  int   `json:"days"`  // until the next try
}

type savedDeadLinks struct {
	Version int                 `json:"version"`
	Links   map[string]deadLink `json:"links"` // by deadLinkKey
}

func (l deadLink) next() time.Time {
	return time.Unix(l.Tried, 0).Add(time.Duration(l.Days)*24*time.Hour - deadLinkSlack)
}

// waiting reports whether it is too early to try the link again. A try in the
// future means that the clock was wrong, so it does not count.
func (l deadLink) waiting(now time.Time) bool {
	return !now.Before(time.Unix(l.Tried, 0)) && now.Before(l.next())
}

// date is the day of the next try. Rows hold it apart from the reason, so the
// report's summary counts all these videos together.
func (l deadLink) date() string { return l.next().UTC().Format(time.DateOnly) }

const goneReason = "YouTube says this video was removed or is private; scheduled runs try it again later, Download now at once"

// deadLinks is what one run knows about links whose video is gone.
type deadLinks struct {
	stateDir string
	// fresh marks a run someone started from the page, which tries every link.
	fresh bool
	links map[string]deadLink
	// tried holds the links this run found gone. Not even a fresh run tries
	// them again for another folder.
	tried    map[string]bool
	changed  bool
	lastSave time.Time
	// now is replaced in tests.
	now func() time.Time
}

func deadLinkKey(c Candidate) string {
	h := sha256.Sum256([]byte(c.URL))
	return hex.EncodeToString(h[:16])
}

// openDeadLinks reads the saved links. A missing or damaged file counts as
// empty and is replaced.
func openDeadLinks(stateDir string, fresh bool) *deadLinks {
	return &deadLinks{stateDir: stateDir, fresh: fresh, links: readDeadLinks(stateDir), tried: map[string]bool{}, lastSave: time.Now(), now: time.Now}
}

func readDeadLinks(stateDir string) map[string]deadLink {
	empty := map[string]deadLink{}
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return empty
	}
	defer root.Close()
	info, err := root.Lstat(deadLinksFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxDeadLinksBytes {
		return empty
	}
	data, err := root.ReadFile(deadLinksFile)
	var saved savedDeadLinks
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Version != 1 || saved.Links == nil {
		return empty
	}
	for key, l := range saved.Links {
		l.Days = min(max(l.Days, 1), maxDeadDays)
		saved.Links[key] = l
	}
	return saved.Links
}

// skip returns when a link that this run does not try is next tried, or "" when
// this run tries it.
func (d *deadLinks) skip(c Candidate) string {
	key := deadLinkKey(c)
	l, ok := d.links[key]
	if !ok || !d.tried[key] && (d.fresh || !l.waiting(d.now())) {
		return ""
	}
	return l.date()
}

// planned returns when scheduled runs next try a link whose video is gone, or
// "" when they do not wait.
func (d *deadLinks) planned(c Candidate) string {
	if d == nil {
		return ""
	}
	if l, ok := d.links[deadLinkKey(c)]; ok && l.waiting(d.now()) {
		return l.date()
	}
	return ""
}

// learn takes the result of a download and returns it with a clearer error
// for a video that is gone. Any other failure leaves what is known as it is.
func (d *deadLinks) learn(c Candidate, err error) error {
	key, now := deadLinkKey(c), d.now()
	old, known := d.links[key]
	if err == nil {
		if known {
			delete(d.links, key)
			d.changed = true
		}
		return nil
	}
	if gone := (*provider.GoneError)(nil); !errors.As(err, &gone) {
		return err
	}
	l := deadLink{Tried: now.Unix(), Days: 1}
	if known {
		// A try before its time, by someone who chose Download now, does not
		// make the wait longer.
		l.Days = old.Days
		if !now.Before(old.next()) {
			l.Days = min(2*old.Days, maxDeadDays)
		}
	}
	d.links[key], d.tried[key], d.changed = l, true, true
	if time.Since(d.lastSave) >= deadLinkSaveEvery {
		// A long run may be stopped at any time. The save at its end reports
		// a failure.
		_ = d.save()
	}
	return errors.New(goneReason)
}

// save writes the links if they changed, without those nothing asks for.
func (d *deadLinks) save() error {
	now, before := d.now(), len(d.links)
	maps.DeleteFunc(d.links, func(_ string, l deadLink) bool {
		return now.Sub(time.Unix(l.Tried, 0)).Abs() > deadLinkAge
	})
	if extra := len(d.links) - maxDeadLinks; extra > 0 {
		keys := slices.SortedFunc(maps.Keys(d.links), func(a, b string) int { return cmp.Compare(d.links[a].Tried, d.links[b].Tried) })
		for _, key := range keys[:extra] {
			delete(d.links, key)
		}
	}
	if !d.changed && len(d.links) == before {
		return nil
	}
	d.lastSave = time.Now()
	data, err := json.Marshal(savedDeadLinks{Version: 1, Links: d.links})
	if err != nil {
		return err
	}
	if err := writeStateFile(d.stateDir, deadLinksFile, data); err != nil {
		return err
	}
	d.changed = false
	return nil
}
