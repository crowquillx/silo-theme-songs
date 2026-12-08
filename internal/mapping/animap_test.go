package mapping

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// animapFixture is a tiny animap.json: TVDB 1000 season 1 holds AniDB 200
// (episodes 1-12) and 100 (13-24); 300 has no series of its own and lands on
// TVDB 2000's specials; 400 rests on Anime-Lists' default; 500 states nothing;
// 600 is TMDB movie 129 and lands nowhere on TVDB; 700 is on TVDB 4000 s1.
const animapFixture = `{"version":2,"generated_at":"2026-12-01T09:00:00Z","sources":{"mapping":{"revision":"r1"},"anidb":{"titles_dump":"2026-12-01"}},"attribution":{"license":"ODbL-1.0","license_url":"https://opendatacommons.org/licenses/odbl/1-0/","contents_license":"DbCL-1.0","contents_license_url":"https://opendatacommons.org/licenses/dbcl/1-0/","notice":"test"},"anime":[
{"anidb_id":100,"type":"TV","tvdb_id":1000,"last":{"regular":12},"episodes":[{"kind":"regular","start":1,"end":12,"tvdb":[{"season":1,"episode":13}]}]},
{"anidb_id":200,"type":"TV","tvdb_id":1000,"last":{"regular":12,"special":2},"episodes":[{"kind":"regular","start":1,"end":6,"tvdb":[{"season":1,"episode":1}]},{"kind":"regular","start":7,"end":12,"tvdb":[{"season":1,"episode":7,"episode_ids":[1,2,3,4,5,6]}]},{"kind":"special","start":1,"end":1,"tvdb":[{"season":0,"episode":1}]},{"kind":"special","start":2,"end":2,"tvdb":[]}]},
{"anidb_id":300,"type":"OVA","last":{"regular":2},"episodes":[{"kind":"regular","start":1,"end":2,"tvdb":[{"series":2000,"season":0,"episode":5}]}]},
{"anidb_id":400,"type":"TV","tvdb_id":1000,"last":{"regular":10},"episodes":[{"kind":"regular","start":1,"end":10,"tvdb":[{"season":2,"episode":1,"default":true}]}]},
{"anidb_id":500,"type":"TV","tvdb_id":3000,"last":{"regular":12},"episodes":[{"kind":"regular","start":1,"end":12}]},
{"anidb_id":600,"type":"MOVIE","tvdb_id":1000,"last":{"regular":1},"episodes":[{"kind":"regular","start":1,"end":1,"tvdb":[],"tmdb_movies":[129]}]},
{"anidb_id":700,"type":"TV","tvdb_id":4000,"last":{"regular":12},"episodes":[{"kind":"regular","start":1,"end":12,"tvdb":[{"season":1,"episode":1}]}]}
],"entries":[{"anilist_id":1,"type":"TV","ids":{"anidb":[100]},"parts":[{"anidb_id":100,"kind":"regular"}]}],"future_member":{"x":1}}`

func matchIDs(r Result) string {
	ids := []string{}
	for _, m := range r.Matches {
		ids = append(ids, m.AniDBID)
	}
	return strings.Join(ids, ",")
}

func TestAnimapSeasonsMoviesAndFallbacks(t *testing.T) {
	x, err := ParseAnimap([]byte(animapFixture))
	if err != nil {
		t.Fatal(err)
	}
	if x.Rows != 7 || x.GeneratedAt.Format("2006-01-02") != "2026-12-01" {
		t.Fatalf("rows=%d generated=%s", x.Rows, x.GeneratedAt)
	}
	primary, err := ParseAniBridge([]byte(`{"$meta":{"schema_version":"3"},"tvdb_show:1000:s1":{"anidb:999:R":{"1-24":"1-24"}},"tvdb_show:3000:s1":{"anidb:500:R":{"1-12":"1-12"}},"tvdb_show:4000:s2":{"anidb:700:R":{"1-12":"1-12"}},"tvdb_show:5000:s1":{"anidb:800:R":{"1-12":"1-12"}},"tmdb_show:77:s1":{"anidb:100:R":{"1-12":"1-12"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := ParseAnimeLists([]byte(`<anime-list><anime anidbid="700" tvdbid="4000" defaulttvdbseason="3"/></anime-list>`))
	if err != nil {
		t.Fatal(err)
	}
	r := NewResolver(primary, fallback).WithAnimap(x)
	for _, tc := range []struct {
		provider, id string
		season       int
		status       Status
		source, ids  string
	}{
		// Two anime share a season, ordered by where they start on it.
		{"tvdb_show", "1000", 1, Resolved, "animap", "200,100"},
		{"tvdb_show", "1000", 0, Resolved, "animap", "200"},
		// A target on another series.
		{"tvdb_show", "2000", 0, Resolved, "animap", "300"},
		{"tvdb_show", "1000", 2, Resolved, "animap", "400"},
		// animap states nothing for 500, so AniBridge may place it.
		{"tvdb_show", "3000", 1, Resolved, "anibridge", "500"},
		// animap places 700 on season 1 of 4000; AniBridge and Anime-Lists
		// putting it on seasons 2 and 3 are not trusted.
		{"tvdb_show", "4000", 2, Missing, "animap", ""},
		{"tvdb_show", "4000", 3, Missing, "animap", ""},
		// animap knows nothing of 800.
		{"tvdb_show", "5000", 1, Resolved, "anibridge", "800"},
		// animap has no TMDB TV: AniBridge answers even for anime animap holds.
		{"tmdb_show", "77", 1, Resolved, "anibridge", "100"},
		{"tmdb_movie", "129", 0, Resolved, "animap", "600"},
		{"tmdb_movie", "130", 0, Missing, "", ""},
	} {
		got := r.Resolve(Query{Provider: tc.provider, ID: tc.id, Season: tc.season})
		if got.Status != tc.status || got.Provenance.Name != tc.source || matchIDs(got) != tc.ids {
			t.Errorf("%s:%s:s%d = %s %q %q (%s); want %s %q %q", tc.provider, tc.id, tc.season, got.Status, got.Provenance.Name, matchIDs(got), got.Reason, tc.status, tc.source, tc.ids)
		}
	}
	got := r.Resolve(Query{Provider: "tvdb_show", ID: "1000", Season: 1})
	if got.Matches[0].Coverage[0] != (Span{First: 1, Last: 12}) || got.Matches[0].CoverageUnknown || got.Matches[1].Coverage[0] != (Span{First: 13, Last: 24}) {
		t.Fatalf("coverage: %+v", got.Matches)
	}
	if got := r.Resolve(Query{Provider: "tvdb_show", ID: "1000", Season: 0}); got.Matches[0].Scope != "S" {
		t.Fatalf("specials scope: %+v", got)
	}
	if got := r.Resolve(Query{Provider: "tvdb_show", ID: "1000", Season: 2}); !got.Matches[0].CoverageUnknown {
		t.Fatalf("a default landing must be uncertain: %+v", got)
	}
	if got := r.Resolve(Query{Provider: "tvdb_show", ID: "1000", Season: 1, Episodes: []int{14}}); matchIDs(got) != "100" {
		t.Fatalf("episode filter: %+v", got)
	}
	// Manual mappings beat animap.
	if got := r.Resolve(Query{Provider: "tvdb_show", ID: "1000", Season: 1, ManualAniDBIDs: []string{"42"}}); got.Provenance.Name != "manual" || matchIDs(got) != "42" {
		t.Fatalf("manual: %+v", got)
	}
	// Without animap, AniBridge answers as before.
	if got := NewResolver(primary, fallback).Resolve(Query{Provider: "tvdb_show", ID: "1000", Season: 1}); got.Provenance.Name != "anibridge" || matchIDs(got) != "999" {
		t.Fatalf("no animap: %+v", got)
	}
}

func TestAnimapRejectsBadFiles(t *testing.T) {
	good := animapFixture
	for name, data := range map[string]string{
		"empty":          ``,
		"version 3":      strings.Replace(good, `"version":2`, `"version":3`, 1),
		"version later":  `{"generated_at":"2026-12-01T09:00:00Z","version":2}`,
		"earlier shape":  strings.Replace(good, `"mapping":{"revision":"r1"}`, `"anime_lists":{}`, 1),
		"licence":        strings.Replace(good, `"ODbL-1.0"`, `"CC0"`, 1),
		"run order":      strings.Replace(good, `"start":1,"end":12,"tvdb":[{"season":1,"episode":13}]`, `"start":12,"end":1,"tvdb":[{"season":1,"episode":13}]`, 1),
		"own series":     strings.Replace(good, `"tvdb":[{"season":1,"episode":13}]`, `"tvdb":[{"series":1000,"season":1,"episode":13}]`, 1),
		"row order":      strings.Replace(good, `"anidb_id":700`, `"anidb_id":7`, 1),
		"no anime":       `{"version":2,"generated_at":"2026-12-01T09:00:00Z","sources":{},"attribution":{"license":"ODbL-1.0","contents_license":"DbCL-1.0"},"anime":[],"entries":[]}`,
		"truncated":      good[:len(good)-40],
		"trailing data":  good + `{}`,
		"repeated key":   strings.Replace(good, `"version":2,`, `"version":2,"version":2,`, 1),
		"fraction":       strings.Replace(good, `"episode":13}`, `"episode":13.5}`, 1),
		"missing season": strings.Replace(good, `{"season":2,"episode":1,"default":true}`, `{"episode":1}`, 1),
	} {
		if _, err := ParseAnimap([]byte(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// githubTransport sends every request to a test server, keeping its URL.
type githubTransport struct{ srv *httptest.Server }

func (g githubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u, _ := url.Parse(g.srv.URL)
	out := req.Clone(req.Context())
	out.URL.Host = u.Host
	out.Host = req.URL.Host
	return g.srv.Client().Transport.RoundTrip(out)
}

func TestUpdateAnimapChecksTagFirstAndVerifies(t *testing.T) {
	data := []byte(animapFixture)
	sum := sha256.Sum256(data)
	sidecar := hex.EncodeToString(sum[:]) + "  animap.json\n"
	tag := "v2026.12.01"
	var downloads atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cplieger/animap/releases/latest":
			http.Redirect(w, r, "https://github.com/cplieger/animap/releases/tag/"+tag, http.StatusFound)
		case "/cplieger/animap/releases/download/v2026.12.01/animap.json":
			downloads.Add(1)
			w.Write(data)
		case "/cplieger/animap/releases/download/v2026.12.01/animap.json.sha256":
			w.Write([]byte(sidecar))
		case "/cplieger/animap/releases/download/v2026.12.08/animap.json":
			downloads.Add(1)
			w.Write(append([]byte(nil), data[:len(data)-1]...))
		case "/cplieger/animap/releases/download/v2026.12.08/animap.json.sha256":
			w.Write([]byte(sidecar))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := NewStore(&http.Client{Transport: githubTransport{srv}})
	ctx := context.Background()
	meta, got, err := s.UpdateAnimap(ctx, "", AnimapMeta{})
	if err != nil || got == nil || meta.Tag != tag || meta.URL != DefaultAnimapURL || meta.SHA256 != hex.EncodeToString(sum[:]) || meta.CheckedAt.IsZero() {
		t.Fatalf("first update: %+v %v", meta, err)
	}
	if x := s.Animap(); x == nil || x.Source.Version != tag {
		t.Fatalf("not installed: %+v", x)
	}
	// Same tag: no download.
	again, got, err := s.UpdateAnimap(ctx, "", meta)
	if err != nil || got != nil || downloads.Load() != 1 || again.Tag != tag {
		t.Fatalf("unchanged tag downloaded again: %+v %v downloads=%d", again, err, downloads.Load())
	}
	// A new release whose file does not match its checksum is refused and
	// the held copy stays.
	tag = "v2026.12.08"
	failed, got, err := s.UpdateAnimap(ctx, "", meta)
	if err == nil || got != nil || failed.Tag != "v2026.12.01" || s.Animap().Source.Version != "v2026.12.01" {
		t.Fatalf("bad checksum accepted: %+v %v", failed, err)
	}
}

func TestUpdateAnimapOtherURLUsesETag(t *testing.T) {
	data := []byte(animapFixture)
	sum := sha256.Sum256(data)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/animap.json":
			if r.Header.Get("If-None-Match") == `"e1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"e1"`)
			w.Write(data)
		case "/animap.json.sha256":
			w.Write([]byte(hex.EncodeToString(sum[:])))
		}
	}))
	defer srv.Close()
	s := NewStore(srv.Client())
	meta, got, err := s.UpdateAnimap(context.Background(), srv.URL+"/animap.json", AnimapMeta{})
	if err != nil || got == nil || meta.ETag != `"e1"` || s.Animap().Source.Version != "built 2026-12-01" {
		t.Fatalf("first: %+v %v", meta, err)
	}
	meta, got, err = s.UpdateAnimap(context.Background(), srv.URL+"/animap.json", meta)
	if err != nil || got != nil || meta.CheckedAt.IsZero() {
		t.Fatalf("not modified: %+v %v", meta, err)
	}
}
