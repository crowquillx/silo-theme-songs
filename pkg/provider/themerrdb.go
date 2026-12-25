package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

// ThemerrDB is published at themerr.lizardbyte.dev. The earlier app.lizardbyte.dev/ThemerrDB
// path now answers 404 for every id, which this provider reads as "no theme".
const defaultDBURL = "https://themerr.lizardbyte.dev/ThemerrDB"

type dbEntry struct {
	url     string
	code    Code
	asked   time.Time
	expires time.Time
	used    time.Time
}

// ThemerrDB is an exact TMDB lookup client with a bounded in-memory cache.
// With StateDir set it also keeps answers on disk; see themerrdb_saved.go.
type ThemerrDB struct {
	BaseURL     string // empty uses the official endpoint; HTTP only for loopback tests
	Client      *http.Client
	PositiveTTL time.Duration
	NegativeTTL time.Duration
	MaxEntries  int
	// StateDir is where known theme URLs and the published index are saved.
	// Empty asks ThemerrDB for every ID the memory cache does not hold.
	StateDir string
	// RecheckEveryRun asks again for saved URLs that are hours old instead of
	// about a week old, so a changed theme is found by the next run.
	RecheckEveryRun bool
	// ProbeDelay is the pause after a failed lookup; it doubles with each
	// further one. 0 means 15 seconds.
	ProbeDelay time.Duration

	mu    sync.Mutex
	cache map[string]dbEntry

	saved savedAnswers
}

func (d *ThemerrDB) Lookup(ctx context.Context, kind Kind, tmdbID string) (string, error) {
	if (kind != TV && kind != Movie) || !numericID.MatchString(tmdbID) {
		return "", &Error{MissingID, "themerrdb"}
	}
	if d.StateDir != "" {
		return d.lookupSaved(ctx, kind, tmdbID, false)
	}
	if entry, ok := d.cached(kind, tmdbID); ok {
		return entry.answer()
	}
	return d.ask(ctx, kind, tmdbID)
}

func dbKey(kind Kind, tmdbID string) string { return string(kind) + "/" + tmdbID }

func dbFolder(kind Kind) string {
	if kind == Movie {
		return "movies"
	}
	return "tv_shows"
}

func (e dbEntry) answer() (string, error) {
	if e.code != "" {
		return "", &Error{e.code, "themerrdb"}
	}
	return e.url, nil
}

// cached returns an answer from this process that is still current.
func (d *ThemerrDB) cached(kind Kind, tmdbID string) (dbEntry, bool) {
	key, now := dbKey(kind, tmdbID), time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.cache[key]
	if !ok || !now.Before(entry.expires) {
		return dbEntry{}, false
	}
	entry.used = now
	d.cache[key] = entry
	return entry, true
}

// endpoint returns the URL of a published file and a client that paces
// requests to it.
func (d *ThemerrDB) endpoint(path string) (*url.URL, *http.Client, error) {
	base := d.BaseURL
	if base == "" {
		base = defaultDBURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname()))) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, nil, &Error{Malformed, "themerrdb endpoint"}
	}
	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	copyClient := *client
	copyClient.Transport = ratelimit.Wrap(client.Transport, ratelimit.ExternalInterval)
	if copyClient.Timeout == 0 || copyClient.Timeout > 15*time.Second {
		copyClient.Timeout = 15 * time.Second
	}
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
	return u.JoinPath(path), &copyClient, nil
}

func dbRequest(ctx context.Context, u *url.URL) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", ratelimit.UserAgent)
	return req
}

// ask looks one ID up at ThemerrDB and keeps the answer in memory.
func (d *ThemerrDB) ask(ctx context.Context, kind Kind, tmdbID string) (string, error) {
	key := dbKey(kind, tmdbID)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	u, client, err := d.endpoint(dbFolder(kind) + "/themoviedb/" + tmdbID + ".json")
	if err != nil {
		return "", err
	}
	var value string
	var code Code
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		resp, e := client.Do(dbRequest(ctx, u))
		if ctx.Err() != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return "", ctx.Err()
		}
		if e != nil {
			code = Transient
			if errors.Is(e, ratelimit.ErrDeferred) {
				break
			}
		} else {
			value, code = parseDBResponse(resp)
			resp.Body.Close()
		}
		// An answer cut short is not worth asking for again right away.
		if code != Transient || attempt == 2 || e == nil && resp.StatusCode == http.StatusOK {
			break
		}
		if ratelimit.Waiting(ctx, u) {
			break
		}
		wait := time.Duration(100*(1<<attempt)) * time.Millisecond
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	if code == "" || code == Absent {
		ttl := d.PositiveTTL
		if code == Absent {
			ttl = d.NegativeTTL
		}
		if ttl <= 0 {
			if code == Absent {
				ttl = 30 * time.Minute
			} else {
				ttl = 6 * time.Hour
			}
		}
		if ttl > 24*time.Hour {
			ttl = 24 * time.Hour
		}
		max := d.MaxEntries
		if max <= 0 {
			max = 256
		}
		if max > 4096 {
			max = 4096
		}
		d.mu.Lock()
		if d.cache == nil {
			d.cache = make(map[string]dbEntry)
		}
		if len(d.cache) >= max {
			oldest := ""
			var when time.Time
			for k, entry := range d.cache {
				if oldest == "" || entry.used.Before(when) {
					oldest, when = k, entry.used
				}
			}
			delete(d.cache, oldest)
		}
		now := time.Now()
		d.cache[key] = dbEntry{url: value, code: code, asked: now, expires: now.Add(ttl), used: now}
		d.mu.Unlock()
	}
	if code != "" {
		return "", &Error{code, "themerrdb"}
	}
	return value, nil
}

// readDBResponse returns the body of a successful answer of at most max bytes.
func readDBResponse(resp *http.Response, max int64) ([]byte, Code) {
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		return nil, Absent
	case http.StatusOK:
	default:
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return nil, Transient
		}
		return nil, Malformed
	}
	if resp.ContentLength > max {
		return nil, Malformed
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, Transient
	}
	if int64(len(data)) > max {
		return nil, Malformed
	}
	return data, ""
}

func parseDBResponse(resp *http.Response) (string, Code) {
	data, code := readDBResponse(resp, 128*1024)
	if code != "" {
		return "", code
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil || obj == nil {
		return "", Malformed
	}
	raw, ok := obj["youtube_theme_url"]
	if !ok || string(raw) == "null" {
		return "", Absent
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", Malformed
	}
	if value == "" {
		return "", Absent
	}
	return value, ""
}

func isLoopback(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }
