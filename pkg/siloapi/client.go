// Package siloapi implements the native V2 catalog contract the plugin reads,
// plus the scan request it makes after publishing a theme.
package siloapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

type Library struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	Paths   []string `json:"paths"`
	Enabled bool     `json:"enabled"`
}
type File struct {
	ID           string `json:"id"`
	LibraryID    string `json:"library_id"`
	Path         string `json:"file_path"`
	ObservedRoot string `json:"observed_root_path"`
}
type Version struct {
	FileID string `json:"file_id"`
	Path   string `json:"file_path"`
}
type Themes struct {
	OwnerID string `json:"owner_id"`
	Items   []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"items"`
}
type Item struct {
	ID       string    `json:"content_id"`
	Type     string    `json:"type"`
	Title    string    `json:"title"`
	Year     int       `json:"year"`
	TMDB     string    `json:"tmdb_id"`
	TVDB     string    `json:"tvdb_id"`
	IMDB     string    `json:"imdb_id"`
	Versions []Version `json:"versions"`
	Themes   *Themes   `json:"themes"`
}
type Season struct {
	ID     string `json:"content_id"`
	Number int    `json:"season_number"`
	Title  string `json:"title"`
}
type Episode struct {
	ID     string    `json:"content_id"`
	Season int       `json:"season_number"`
	Number int       `json:"episode_number"`
	Files  []Version `json:"files"`
}
type Membership struct {
	File
	ItemID   string
	Kind     string
	Season   int
	Episode  int
	SeasonID string
}
type Inventory struct {
	Library  Library
	Items    []Item
	Files    []Membership
	Seasons  map[string][]Season
	Refusals map[string]string
	// Unmatched holds admin files of an item that are absent from the
	// catalog. Silo keeps rows for deleted files, such as releases replaced
	// by an upgrade, so the resolver checks whether each still exists.
	Unmatched map[string][]File
	// Unread lists the items whose reads failed for a transient reason. They
	// are in none of the fields above. The resolver finds their videos on
	// disk as unknown ones, so a folder they share is still refused.
	Unread []Unread
	// Listed holds the items known only from Silo's catalog listing; see
	// ListFiles.
	Listed map[string]bool

	index *fileIndex // set by Index
}

// Unread is an item a library read had to leave out.
type Unread struct {
	ID    string
	Title string // empty when only the ID was known
	Err   *RequestError
}
type Client struct {
	base    *url.URL
	key     string
	http    *http.Client
	timeout time.Duration // for each request attempt
	mu      sync.Mutex
	profile string // empty until the primary profile is looked up
}

// New never follows redirects with the Silo credential. Plain HTTP is allowed
// for an operator-selected internal Silo endpoint, never for provider downloads.
func New(base, key, profile string) (*Client, error) {
	u, e := url.Parse(base)
	if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid Silo base URL")
	}
	if key == "" {
		return nil, errors.New("Silo API key is required")
	}
	return &Client{base: u, key: key, profile: profile, timeout: DefaultTimeout, http: &http.Client{Transport: ratelimit.Wrap(nil, ratelimit.SiloInterval), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// SetTimeout sets how long each request may take. Call it before any read.
func (c *Client) SetTimeout(d time.Duration) { c.timeout = d }

// profileID returns the configured profile, or the API key owner's primary
// profile when none is configured.
func (c *Client) profileID(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.profile != "" {
		return c.profile, nil
	}
	var v struct {
		Items []struct {
			ID      string `json:"id"`
			Primary bool   `json:"is_primary"`
		} `json:"items"`
	}
	if e := c.request(ctx, "/profiles", nil, "", &v); e != nil {
		return "", e
	}
	for _, p := range v.Items {
		if p.Primary && p.ID != "" {
			c.profile = p.ID
			return p.ID, nil
		}
	}
	return "", errors.New("the API key's account has no primary profile; set profile_id")
}

// ProfileLimits are the limits Silo applies to the profile the plugin reads
// the catalog as. Silo hides a title that breaks any of them from the
// profile, with its seasons and episodes, so the plugin never sees it.
type ProfileLimits struct {
	Name             string
	ExcludedTags     []string
	MaxContentRating string
	MaxAdvisoryAge   int
	// MaxPlaybackQuality hides the files above it, but not their titles.
	MaxPlaybackQuality string
}

// Any reports whether the profile has a limit that hides titles.
func (l ProfileLimits) Any() bool {
	return len(l.ExcludedTags) > 0 || l.MaxContentRating != "" || l.MaxAdvisoryAge > 0
}

// ProfileLimits returns the limits of the profile the plugin reads the
// catalog as. ok is false when Silo does not list that profile to the key.
func (c *Client) ProfileLimits(ctx context.Context) (limits ProfileLimits, ok bool, err error) {
	id, err := c.profileID(ctx)
	if err != nil {
		return ProfileLimits{}, false, err
	}
	var v struct {
		Items []struct {
			ID               string   `json:"id"`
			Name             string   `json:"name"`
			ExcludedTags     []string `json:"excluded_tags"`
			MaxContentRating string   `json:"max_content_rating"`
			MaxAdvisoryAge   *int     `json:"max_advisory_age"`
			MaxQuality       string   `json:"max_playback_quality"`
		} `json:"items"`
	}
	if err := c.request(ctx, "/profiles", nil, "", &v); err != nil {
		return ProfileLimits{}, false, err
	}
	for _, p := range v.Items {
		if p.ID != id {
			continue
		}
		limits = ProfileLimits{Name: p.Name, ExcludedTags: p.ExcludedTags, MaxContentRating: p.MaxContentRating, MaxPlaybackQuality: p.MaxQuality}
		if p.MaxAdvisoryAge != nil {
			limits.MaxAdvisoryAge = *p.MaxAdvisoryAge
		}
		return limits, true, nil
	}
	return ProfileLimits{}, false, nil
}

// accountQuality returns the playback quality limit of the API key's account,
// from the account itself or its access group. Like a profile's own limit it
// hides files, but GET /profiles does not show it.
func (c *Client) accountQuality(ctx context.Context) (string, error) {
	var me struct {
		ID string `json:"id"`
	}
	if e := c.get(ctx, "/account/me", nil, &me); e != nil {
		return "", e
	}
	var account struct {
		ID     string `json:"id"`
		Policy *struct {
			MaxQuality *string `json:"max_playback_quality"`
		} `json:"effective_policy"`
	}
	if me.ID != "" {
		if e := c.get(ctx, "/admin/users/"+url.PathEscape(me.ID), nil, &account); e != nil {
			return "", e
		}
	}
	if me.ID == "" || account.ID != me.ID || account.Policy == nil || account.Policy.MaxQuality == nil {
		return "", errors.New("Silo does not show the playback quality limit of the API key's account")
	}
	return *account.Policy.MaxQuality, nil
}

func (c *Client) get(ctx context.Context, route string, q url.Values, out any) error {
	profile, e := c.profileID(ctx)
	if e != nil {
		return e
	}
	return c.request(ctx, route, q, profile, out)
}
func (c *Client) url(route string, q url.Values) url.URL {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v2" + route
	u.RawQuery = q.Encode()
	return u
}

func (c *Client) headers(r *http.Request, profile string) {
	r.Header.Set("Authorization", "Bearer "+c.key)
	if profile != "" {
		r.Header.Set("X-Profile-Id", profile)
	}
	r.Header.Set("Accept", "application/json")
	r.Header.Set("User-Agent", ratelimit.UserAgent)
}

// DefaultTimeout is how long one Silo API request may take.
const DefaultTimeout = 30 * time.Second

const (
	// maxAttempts bounds the requests for one read. A request that times out
	// is repeated once only, since each one costs the whole timeout.
	maxAttempts = 3
	maxTimeouts = 2
	// maxUnreadInRow is how many items in a row may fail before a library
	// read gives up, since then Silo itself is likely unavailable.
	maxUnreadInRow = 10
)

// RequestError is a failed read of one Silo API endpoint.
type RequestError struct {
	// Endpoint is the path below /api/v2, without its query.
	Endpoint string
	// Transient marks a failure a later read of the same endpoint may not
	// have: a timeout, a broken connection or an HTTP 5xx answer. Rate limits
	// are not included, as they concern every request.
	Transient bool
	// Status is the HTTP status Silo refused the read with, or 0.
	Status int
	Err    error
}

func (e *RequestError) Error() string { return "GET " + e.Endpoint + ": " + e.Err.Error() }
func (e *RequestError) Unwrap() error { return e.Err }

// request reads one endpoint, repeating transient failures a few times. Each
// attempt has its own timeout.
func (c *Client) request(ctx context.Context, route string, q url.Values, profile string, out any) error {
	u := c.url(route, q)
	timeouts := 0
	for attempt := 1; ; attempt++ {
		err, retry := c.attempt(ctx, &u, profile, out)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err.Err, context.DeadlineExceeded) {
			timeouts++
		}
		err.Endpoint = route
		if !retry || attempt == maxAttempts || timeouts == maxTimeouts {
			return err
		}
		next, cancel := context.WithTimeout(ctx, c.timeout)
		waiting := ratelimit.Waiting(next, &u)
		cancel()
		if waiting {
			err.Err = fmt.Errorf("%w; Retry-After exceeds remaining request budget, retry later", err.Err)
			return err
		}
	}
}

// attempt sends one request. retry reports whether to send it again.
func (c *Client) attempt(ctx context.Context, u *url.URL, profile string, out any) (failure *RequestError, retry bool) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	r, e := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if e != nil {
		return &RequestError{Err: errors.New("invalid Silo request")}, false
	}
	c.headers(r, profile)
	resp, e := c.http.Do(r)
	if e != nil {
		if ctx.Err() != nil {
			return c.timedOut(), true
		}
		if errors.Is(e, ratelimit.ErrDeferred) {
			return &RequestError{Err: errors.New("Silo read rate limit exceeds remaining request budget; retry later")}, false
		}
		return &RequestError{Transient: true, Err: errors.New("Silo request failed")}, true
	}
	defer resp.Body.Close()
	if code := resp.StatusCode; code != http.StatusOK {
		retry = code == http.StatusTooManyRequests || code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
		return &RequestError{Transient: code >= 500, Status: code, Err: fmt.Errorf("Silo read returned HTTP %d", code)}, retry
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 16<<20+1))
	if e != nil {
		if ctx.Err() != nil {
			return c.timedOut(), true
		}
		return &RequestError{Transient: true, Err: errors.New("incomplete Silo response")}, true
	}
	if len(b) > 16<<20 {
		return &RequestError{Err: errors.New("Silo response exceeds 16 MiB")}, false
	}
	if e = json.Unmarshal(b, out); e != nil {
		return &RequestError{Err: errors.New("invalid Silo JSON response")}, false
	}
	return nil, false
}

func (c *Client) timedOut() *RequestError {
	return &RequestError{Transient: true, Err: fmt.Errorf("no complete response within %s: %w", c.timeout, context.DeadlineExceeded)}
}

func pages[T any](ctx context.Context, c *Client, path string, q url.Values, paginated bool) ([]T, error) {
	rows, _, err := pagesUntil[T](ctx, c, path, q, paginated, nil)
	return rows, err
}

// pagesUntil reads a collection until its last page or until enough, when not
// nil, returns true for a page and the collection's exact total. It is not
// asked when Silo gives no exact total. all reports whether every page was
// read.
func pagesUntil[T any](ctx context.Context, c *Client, path string, q url.Values, paginated bool, enough func(page []T, total int) bool) (result []T, all bool, err error) {
	if q == nil {
		q = url.Values{}
	}
	if paginated && !q.Has("limit") {
		q.Set("limit", "100")
	}
	seen := map[string]bool{}
	for page := 0; page < 10000; page++ {
		var data struct {
			Items []T `json:"items"`
			Page  *struct {
				Next string `json:"next_cursor"`
				More bool   `json:"has_more"`
			} `json:"page"`
			Total int  `json:"total"`
			Exact bool `json:"total_exact"`
		}
		if e := c.get(ctx, path, q, &data); e != nil {
			return nil, false, e
		}
		if data.Items == nil {
			return nil, false, errors.New("Silo collection is missing items")
		}
		result = append(result, data.Items...)
		if len(result) > 1000000 {
			return nil, false, errors.New("Silo inventory limit exceeded")
		}
		if data.Page == nil || (!data.Page.More && data.Page.Next == "") {
			return result, true, nil
		}
		if !paginated {
			return nil, false, errors.New("bounded Silo collection unexpectedly requires pagination")
		}
		if !data.Page.More || data.Page.Next == "" || seen[data.Page.Next] || len(data.Items) == 0 {
			return nil, false, errors.New("incomplete or repeated Silo pagination")
		}
		if enough != nil && data.Exact && enough(data.Items, data.Total) {
			return result, false, nil
		}
		seen[data.Page.Next] = true
		q.Set("cursor", data.Page.Next)
	}
	return nil, false, errors.New("Silo pagination limit exceeded")
}
func (c *Client) Libraries(ctx context.Context) ([]Library, error) {
	libs, e := pages[Library](ctx, c, "/libraries", nil, false)
	for _, l := range libs {
		for i, p := range l.Paths {
			// Older Silo versions saved library paths as typed, such as
			// with a trailing slash.
			if filepath.IsAbs(p) {
				l.Paths[i] = filepath.Clean(p)
			}
		}
	}
	return libs, e
}

// ErrScanUnavailable means this Silo cannot take scan requests through the
// API, either because it predates them or because it has no scanner.
var ErrScanUnavailable = errors.New("Silo does not accept scan requests through its API")

// RequestScan asks Silo to scan one file or folder of a library. Silo answers
// before the scan runs. The request is not retried: Silo marks it
// non-retryable, and a later discovery check asks again.
func (c *Client) RequestScan(ctx context.Context, libraryID, path string) error {
	profile, e := c.profileID(ctx)
	if e != nil {
		return e
	}
	body, e := json.Marshal(map[string]string{"library_id": libraryID, "path": path})
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u := c.url("/scan", nil)
	r, e := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if e != nil {
		return errors.New("invalid Silo request")
	}
	c.headers(r, profile)
	r.Header.Set("Content-Type", "application/json")
	resp, e := c.http.Do(r)
	if e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Silo scan request failed")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented:
		return ErrScanUnavailable
	}
	return fmt.Errorf("Silo scan request returned HTTP %d", resp.StatusCode)
}

func Eligible(l Library) bool {
	switch l.Type {
	case "movie", "movies", "tv", "series", "mixed":
		return true
	}
	return false
}
func (c *Client) ThemeCapability(ctx context.Context) error {
	var v struct {
		State string `json:"state"`
	}
	if e := c.get(ctx, "/catalog/themes/capabilities", nil, &v); e != nil {
		return e
	}
	if v.State != "available" {
		return errors.New("theme audio capability unavailable")
	}
	return nil
}
func (c *Client) Detail(ctx context.Context, id, library string) (Item, error) {
	var v Item
	e := c.get(ctx, "/catalog/items/"+id, url.Values{"library_id": {library}}, &v)
	if e == nil && v.ID != id {
		e = errors.New("catalog item identity mismatch")
	}
	return v, e
}
func (c *Client) Inventory(ctx context.Context, lib Library) (Inventory, error) {
	return c.InventoryProgress(ctx, lib, nil)
}

// InventoryProgress reads a library and reports each item read. Items that
// fail for a transient reason are listed as unread.
func (c *Client) InventoryProgress(ctx context.Context, lib Library, progress func(done, total int)) (Inventory, error) {
	items, e := c.Catalog(ctx, lib)
	if e != nil {
		return newInventory(lib), e
	}
	return c.ReadItems(ctx, items, newInventory(lib), nil, progress)
}

// Catalog lists the movies and series of a library in title order.
func (c *Client) Catalog(ctx context.Context, lib Library) ([]Item, error) {
	if !Eligible(lib) {
		return nil, errors.New("unsupported library kind")
	}
	rows, e := pages[Item](ctx, c, "/catalog", url.Values{"library_id": {lib.ID}, "sort": {"title"}}, true)
	if e != nil {
		return nil, e
	}
	seen := map[string]bool{}
	var items []Item
	for _, row := range rows {
		if row.Type != "movie" && row.Type != "series" {
			continue
		}
		if seen[row.ID] {
			return nil, errors.New("duplicate catalog item")
		}
		seen[row.ID] = true
		items = append(items, row)
	}
	return items, nil
}

// ReadItems reads each of items, except those keep reports, which it takes from
// listed. After a failed read it reads the next item too, so that the failures
// in a row that end the library mean the same as when every item is read.
func (c *Client) ReadItems(ctx context.Context, items []Item, listed Inventory, keep func(id string) bool, progress func(done, total int)) (Inventory, error) {
	inv := newInventory(listed.Library)
	read := c.itemReader(ctx, &inv)
	failed := false
	for i, item := range items {
		if progress != nil {
			progress(i, len(items))
		}
		if keep != nil && keep(item.ID) && !failed {
			inv.take(listed, item)
			continue
		}
		unread := len(inv.Unread)
		if e := read(item.ID, item.Title); e != nil {
			return inv, e
		}
		failed = len(inv.Unread) > unread
	}
	return inv, nil
}

// ItemIDs lists the movies and series in a library without reading them.
func (c *Client) ItemIDs(ctx context.Context, lib Library) ([]string, error) {
	rows, e := pages[Item](ctx, c, "/catalog", url.Values{"library_id": {lib.ID}, "sort": {"title"}}, true)
	if e != nil {
		return nil, e
	}
	return itemIDs(rows), nil
}

// NewestItemIDs lists the movies and series in a library, the last added
// first, until enough returns true for the IDs of a page and the library's
// exact number of movies and series. all reports whether it listed the whole
// library. A Silo that refuses the query is asked for the whole library as
// ItemIDs does.
func (c *Client) NewestItemIDs(ctx context.Context, lib Library, enough func(page []string, total int) bool) (ids []string, all bool, err error) {
	// The type keeps other kinds of items a mixed library holds out of the
	// total.
	q := url.Values{"library_id": {lib.ID}, "type": {"video"}, "sort": {"-added_at"}}
	rows, all, err := pagesUntil(ctx, c, "/catalog", q, true, func(page []Item, total int) bool {
		return enough(itemIDs(page), total)
	})
	var refused *RequestError
	if errors.As(err, &refused) && (refused.Status == http.StatusBadRequest || refused.Status == http.StatusUnprocessableEntity) {
		ids, err = c.ItemIDs(ctx, lib)
		return ids, err == nil, err
	}
	if err != nil {
		return nil, false, err
	}
	return itemIDs(rows), all, nil
}

func itemIDs(rows []Item) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Type == "movie" || row.Type == "series" {
			ids = append(ids, row.ID)
		}
	}
	return ids
}

// InventoryItems reads the listed items of a library and reports each item
// read. Unknown IDs fail the read; items that fail for a transient reason are
// listed as unread.
func (c *Client) InventoryItems(ctx context.Context, lib Library, ids []string, progress func(done, total int)) (Inventory, error) {
	inv := newInventory(lib)
	if !Eligible(lib) {
		return inv, errors.New("unsupported library kind")
	}
	read := c.itemReader(ctx, &inv)
	for i, id := range ids {
		if progress != nil {
			progress(i, len(ids))
		}
		if e := read(id, ""); e != nil {
			return inv, e
		}
	}
	return inv, nil
}

// ItemInventory reads one item of a library. The resolver refuses unknown
// videos on disk, so files of other items in the same folder still block it.
func (c *Client) ItemInventory(ctx context.Context, lib Library, id string) (Inventory, error) {
	inv := newInventory(lib)
	if !Eligible(lib) {
		return inv, errors.New("unsupported library kind")
	}
	return inv, c.addItem(ctx, &inv, id, map[string]bool{})
}

func newInventory(lib Library) Inventory {
	return Inventory{Library: lib, Seasons: map[string][]Season{}, Refusals: map[string]string{}, Unmatched: map[string][]File{}, Listed: map[string]bool{}}
}

// itemReader returns a function that adds one item to inv. An item that fails
// for a transient reason is listed as unread instead. Any other failure, or
// too many unread items in a row, is returned and ends the library read.
func (c *Client) itemReader(ctx context.Context, inv *Inventory) func(id, title string) error {
	filesSeen := map[string]bool{}
	inRow := 0
	return func(id, title string) error {
		e := c.addItem(ctx, inv, id, filesSeen)
		var failed *RequestError
		if e == nil || !errors.As(e, &failed) || !failed.Transient {
			inRow = 0
			return e
		}
		inv.Unread = append(inv.Unread, Unread{ID: id, Title: title, Err: failed})
		if inRow++; inRow == maxUnreadInRow {
			return fmt.Errorf("%d items in a row could not be read, the last with: %w", inRow, e)
		}
		return nil
	}
}

// addItem reads an item and adds it to inv. All its requests come before the
// first change, so a failed read leaves nothing of the item behind.
func (c *Client) addItem(ctx context.Context, inv *Inventory, id string, filesSeen map[string]bool) error {
	lib := inv.Library
	item, e := c.Detail(ctx, id, lib.ID)
	if e != nil {
		return e
	}
	fs, e := pages[File](ctx, c, "/admin/items/"+item.ID+"/files", nil, true)
	if e != nil {
		return e
	}
	membership := map[string]Membership{}
	var seasons []Season
	if item.Type == "series" {
		seasons, e = pages[Season](ctx, c, "/catalog/series/"+item.ID+"/seasons", url.Values{"library_id": {lib.ID}}, false)
		if e != nil {
			return e
		}
		for _, s := range seasons {
			eps, e := pages[Episode](ctx, c, fmt.Sprintf("/catalog/series/%s/seasons/%d/episodes", item.ID, s.Number), url.Values{"library_id": {lib.ID}}, false)
			if e != nil {
				return e
			}
			for _, ep := range eps {
				if ep.Season != s.Number {
					return errors.New("episode season mismatch")
				}
				for _, f := range ep.Files {
					if old, ok := membership[f.FileID]; ok {
						// A multi-episode file (S01E01-E03) is listed under each of its
						// episodes. Within one season its destination is the same, so the
						// lowest episode stands for it. Taking the lowest rather than the
						// first listed keeps the destination fingerprint and the episode
						// folder check independent of Silo's row order. Only a file
						// claimed by two seasons is ambiguous.
						if old.Season != ep.Season {
							return errors.New("ambiguous episode file membership")
						}
						if ep.Number >= old.Episode {
							continue
						}
					}
					membership[f.FileID] = Membership{ItemID: item.ID, Kind: item.Type, Season: ep.Season, Episode: ep.Number, SeasonID: s.ID}
				}
			}
		}
	} else {
		// The dedicated versions route carries the complete bounded version set.
		versions, e := pages[Version](ctx, c, "/catalog/items/"+item.ID+"/versions", url.Values{"library_id": {lib.ID}}, false)
		if e != nil {
			return e
		}
		for _, f := range versions {
			membership[f.FileID] = Membership{ItemID: item.ID, Kind: item.Type, Season: -1}
		}
	}
	inv.Items = append(inv.Items, item)
	if item.Type == "series" {
		inv.Seasons[item.ID] = seasons
	}
	matched := make(map[string]bool, len(membership))
	// Catalog reads list the item's files from every library unless the Silo
	// administrator turns on catalog.scope_versions_to_library. A catalog file
	// the admin inventory places in another library belongs to that library's
	// run, so it is not missing here.
	elsewhere := map[string]bool{}
	for _, f := range fs {
		if f.LibraryID != lib.ID {
			if f.LibraryID != "" {
				elsewhere[f.ID] = true
			}
			continue
		}
		if filesSeen[f.ID] {
			return errors.New("file assigned to multiple catalog items")
		}
		filesSeen[f.ID] = true
		m, ok := membership[f.ID]
		if !ok {
			inv.Unmatched[item.ID] = append(inv.Unmatched[item.ID], f)
			continue
		}
		matched[f.ID] = true
		if f.Path == "" || !filepath.IsAbs(f.Path) || strings.Contains(f.Path, "\x00") {
			inv.Refusals[item.ID] = "nonlocal or hidden media path"
			continue
		}
		m.File = f
		inv.Files = append(inv.Files, m)
	}
	for id := range membership {
		if !matched[id] && !elsewhere[id] {
			inv.Refusals[item.ID] = "catalog file missing from selected library admin inventory"
			break
		}
	}
	return nil
}

// Discovered checks a specific filename-derived title and exact native owner.
func (c *Client) Discovered(ctx context.Context, owner, library, title string) (bool, error) {
	d, e := c.Detail(ctx, owner, library)
	if e != nil {
		return false, e
	}
	if d.Themes == nil || d.Themes.OwnerID != owner {
		return false, nil
	}
	count := 0
	for _, s := range d.Themes.Items {
		if s.Title == title {
			count++
		}
	}
	return count == 1, nil
}
