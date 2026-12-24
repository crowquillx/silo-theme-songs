package mapping

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/ratelimit"
)

const DefaultAniBridgeURL = "https://github.com/anibridge/anibridge-mappings/releases/download/v3/mappings.min.json"
const DefaultAnimeListsURL = "https://raw.githubusercontent.com/Anime-Lists/anime-lists/master/anime-list-full.xml"
const DefaultAnimapURL = "https://github.com/cplieger/animap/releases/latest/download/animap.json"

// animapTimeout bounds one animap download, about 11 MB.
const animapTimeout = 2 * time.Minute

// Store holds immutable parsed snapshots. The parent can persist source bytes
// using its own state store and call Load after restart. A failed update leaves
// the previously installed snapshot in place.
type Store struct {
	mu                sync.RWMutex
	animap            *Animap
	primary, fallback *Snapshot
	HTTP              *http.Client
}

func NewStore(client *http.Client) *Store {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &Store{HTTP: client}
}
func (s *Store) HasSnapshots() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.animap != nil || s.primary != nil || s.fallback != nil
}
func (s *Store) Resolver() *Resolver {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return NewResolver(s.primary, s.fallback).WithAnimap(s.animap)
}

// Animap returns the installed animap index, or nil.
func (s *Store) Animap() *Animap {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.animap
}

// LoadAnimap installs an animap file; version names its release.
func (s *Store) LoadAnimap(data []byte, version string) (*Animap, error) {
	parsed, e := ParseAnimap(data)
	if e != nil {
		return nil, e
	}
	parsed.Source.Version = version
	if version == "" {
		parsed.Source.Version = "built " + parsed.GeneratedAt.Format(time.DateOnly)
	}
	s.mu.Lock()
	s.animap = parsed
	s.mu.Unlock()
	return parsed, nil
}

func (s *Store) LoadAniBridge(data []byte) (Source, error) {
	parsed, e := ParseAniBridge(data)
	if e != nil {
		return Source{}, e
	}
	s.mu.Lock()
	s.primary = parsed
	s.mu.Unlock()
	return parsed.Source, nil
}
func (s *Store) LoadAnimeLists(data []byte) (Source, error) {
	parsed, e := ParseAnimeLists(data)
	if e != nil {
		return Source{}, e
	}
	s.mu.Lock()
	s.fallback = parsed
	s.mu.Unlock()
	return parsed.Source, nil
}

type getOptions struct {
	header     http.Header   // extra request headers, such as If-None-Match
	noRedirect bool          // return a redirect instead of following it
	limit      int64         // body cap; MaxSnapshotBytes when 0
	timeout    time.Duration // 30 seconds when 0
}
type getResult struct {
	status int
	data   []byte
	header http.Header
}

// get requests one HTTPS URL with origin pacing and retries. It returns 200
// with its body, 304 when the request was conditional, or a redirect when
// noRedirect is set; any other status is an error.
func (s *Store) get(ctx context.Context, rawURL string, o getOptions) (getResult, error) {
	u, e := url.Parse(rawURL)
	if e != nil || u.Scheme != "https" || u.Host == "" {
		return getResult{}, errors.New("mapping URL must use HTTPS")
	}
	if o.limit <= 0 {
		o.limit = MaxSnapshotBytes
	}
	if o.timeout <= 0 {
		o.timeout = 30 * time.Second
	}
	requestCtx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	client := s.HTTP
	if client == nil {
		client = &http.Client{Timeout: o.timeout}
	}
	bounded := *client
	bounded.Timeout = o.timeout
	bounded.Transport = ratelimit.Wrap(client.Transport, ratelimit.ExternalInterval)
	bounded.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if o.noRedirect || next.URL.Scheme != "https" || len(via) > 5 {
			return http.ErrUseLastResponse
		}
		return nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		req, e := http.NewRequestWithContext(requestCtx, http.MethodGet, rawURL, nil)
		if e != nil {
			return getResult{}, e
		}
		for k, v := range o.header {
			req.Header[k] = v
		}
		req.Header.Set("User-Agent", ratelimit.UserAgent)
		resp, e := bounded.Do(req)
		if e != nil {
			if requestCtx.Err() != nil {
				return getResult{}, requestCtx.Err()
			}
			if errors.Is(e, ratelimit.ErrDeferred) {
				return getResult{}, errors.New("mapping rate limit exceeds request budget; retry later")
			}
			return getResult{}, e
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			resp.Body.Close()
			if attempt < 2 && !ratelimit.Waiting(requestCtx, resp.Request.URL) {
				continue
			}
			return getResult{}, fmt.Errorf("mapping HTTP %d; retry later", resp.StatusCode)
		}
		redirect := resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified
		if resp.StatusCode == http.StatusNotModified && len(o.header.Values("If-None-Match")) > 0 || redirect && o.noRedirect {
			resp.Body.Close()
			return getResult{status: resp.StatusCode, header: resp.Header}, nil
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return getResult{}, fmt.Errorf("mapping HTTP %d", resp.StatusCode)
		}
		data, e := io.ReadAll(io.LimitReader(resp.Body, o.limit+1))
		closeErr := resp.Body.Close()
		if e != nil || closeErr != nil {
			return getResult{}, errors.New("incomplete mapping snapshot")
		}
		if int64(len(data)) > o.limit {
			return getResult{}, errors.New("mapping snapshot too large")
		}
		return getResult{status: http.StatusOK, data: data, header: resp.Header}, nil
	}
	return getResult{}, errors.New("mapping retries exhausted")
}

// UpdateAniBridge installs the current AniBridge file. data is nil when the
// held copy is current; a failure leaves the held copy installed.
func (s *Store) UpdateAniBridge(ctx context.Context, rawURL string, held Meta) (Meta, []byte, error) {
	return s.updateSnapshot(ctx, cmp.Or(rawURL, DefaultAniBridgeURL), held, s.LoadAniBridge)
}

// UpdateAnimeLists does the same for Anime-Lists.
func (s *Store) UpdateAnimeLists(ctx context.Context, rawURL string, held Meta) (Meta, []byte, error) {
	return s.updateSnapshot(ctx, cmp.Or(rawURL, DefaultAnimeListsURL), held, s.LoadAnimeLists)
}

// updateSnapshot sends the held copy's ETag, so an unchanged file is not
// downloaded again, and does not parse the bytes it already holds.
func (s *Store) updateSnapshot(ctx context.Context, rawURL string, held Meta, load func([]byte) (Source, error)) (Meta, []byte, error) {
	header := http.Header{}
	if held.SHA256 != "" && held.URL == rawURL && held.ETag != "" {
		header.Set("If-None-Match", held.ETag)
	}
	got, e := s.get(ctx, rawURL, getOptions{header: header})
	if e != nil {
		return held, nil, e
	}
	now := time.Now().UTC()
	if got.status == http.StatusNotModified {
		held.CheckedAt, held.Error, held.ErrorAt = now, "", time.Time{}
		return held, nil, nil
	}
	meta := Meta{URL: rawURL, ETag: got.header.Get("ETag"), SHA256: hash(got.data), FetchedAt: now, CheckedAt: now}
	if meta.SHA256 == held.SHA256 {
		return meta, nil, nil
	}
	if _, e = load(got.data); e != nil {
		return held, nil, e
	}
	return meta, got.data, nil
}

// Meta describes the held copy of one source; SHA256 is empty when there is
// none. The caller persists it beside the file so that a restart neither
// downloads nor checks again early. Tag and GeneratedAt are animap's.
type Meta struct {
	URL         string    `json:"url"`
	Tag         string    `json:"tag,omitempty"`
	ETag        string    `json:"etag,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	GeneratedAt time.Time `json:"generated_at,omitzero"`
	// FetchedAt is when the held copy was downloaded, CheckedAt when a check
	// last found it current or replaced it.
	FetchedAt time.Time `json:"fetched_at,omitzero"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	// Error is the last failed check; it clears on the next success.
	Error   string    `json:"error,omitempty"`
	ErrorAt time.Time `json:"error_at,omitzero"`
}

// latestAsset splits a GitHub "releases/latest/download" URL into its
// repository and file name.
func latestAsset(rawURL string) (repo, name string, ok bool) {
	u, e := url.Parse(rawURL)
	if e != nil || u.Scheme != "https" || u.Host != "github.com" || u.RawQuery != "" {
		return "", "", false
	}
	p := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(p) != 6 || p[2] != "releases" || p[3] != "latest" || p[4] != "download" || p[0] == "" || p[1] == "" || p[5] == "" {
		return "", "", false
	}
	return p[0] + "/" + p[1], p[5], true
}

// latestTag reads the tag GitHub's latest-release redirect names, without
// downloading anything. A renamed repository redirects to its new name first.
func (s *Store) latestTag(ctx context.Context, repo string) (string, string, error) {
	next := "https://github.com/" + repo + "/releases/latest"
	for hop := 0; hop < 3; hop++ {
		got, e := s.get(ctx, next, getOptions{noRedirect: true, limit: 1 << 16})
		if e != nil {
			return "", "", fmt.Errorf("latest release: %w", e)
		}
		if got.status == http.StatusOK {
			return "", "", errors.New("latest release: no redirect to a tag")
		}
		u, e := url.Parse(next)
		if e == nil {
			u, e = u.Parse(got.header.Get("Location"))
		}
		if e != nil || u.Scheme != "https" || u.Host != "github.com" {
			return "", "", errors.New("latest release: unexpected redirect")
		}
		p := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(p) == 5 && p[2] == "releases" && p[3] == "tag" && p[4] != "" {
			return p[0] + "/" + p[1], p[4], nil
		}
		if len(p) != 4 || p[2] != "releases" || p[3] != "latest" {
			return "", "", errors.New("latest release: unexpected redirect")
		}
		next = u.String()
	}
	return "", "", errors.New("latest release: too many redirects")
}

// UpdateAnimap checks for a newer animap release and installs it when there
// is one. For a GitHub "releases/latest/download" URL it compares the latest
// release tag with the held one first; for another URL it sends the held
// ETag. A download must match its ".sha256" sidecar and parse before it
// replaces the held copy. data is nil when the held copy is current; a failure
// leaves the held copy installed.
func (s *Store) UpdateAnimap(ctx context.Context, rawURL string, held Meta) (Meta, []byte, error) {
	if rawURL == "" {
		rawURL = DefaultAnimapURL
	}
	have := held.SHA256 != "" && held.URL == rawURL
	now := time.Now().UTC()
	fileURL, tag := rawURL, ""
	if repo, name, ok := latestAsset(rawURL); ok {
		var e error
		if repo, tag, e = s.latestTag(ctx, repo); e != nil {
			return held, nil, e
		}
		if have && tag == held.Tag {
			held.CheckedAt, held.Error, held.ErrorAt = now, "", time.Time{}
			return held, nil, nil
		}
		fileURL = "https://github.com/" + repo + "/releases/download/" + url.PathEscape(tag) + "/" + url.PathEscape(name)
	}
	header := http.Header{}
	if have && tag == "" && held.ETag != "" {
		header.Set("If-None-Match", held.ETag)
	}
	got, e := s.get(ctx, fileURL, getOptions{header: header, limit: MaxAnimapBytes, timeout: animapTimeout})
	if e != nil {
		return held, nil, e
	}
	if got.status == http.StatusNotModified {
		held.CheckedAt, held.Error, held.ErrorAt = now, "", time.Time{}
		return held, nil, nil
	}
	sum, e := s.get(ctx, fileURL+".sha256", getOptions{limit: 4096})
	if e != nil {
		return held, nil, fmt.Errorf("animap checksum: %w", e)
	}
	want, e := ParseSHA256Sidecar(sum.data)
	if e != nil {
		return held, nil, e
	}
	if hash(got.data) != want {
		return held, nil, errors.New("animap download does not match its SHA-256")
	}
	parsed, e := s.LoadAnimap(got.data, tag)
	if e != nil {
		return held, nil, e
	}
	return Meta{URL: rawURL, Tag: tag, ETag: got.header.Get("ETag"), SHA256: parsed.Source.SHA256, GeneratedAt: parsed.GeneratedAt, FetchedAt: now, CheckedAt: now}, got.data, nil
}
