package siloapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGETRetries429And503WithoutChangingRequest(t *testing.T) {
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/libraries" || r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-Profile-Id") != "primary" {
			t.Errorf("retry changed native request: %+v", r)
		}
		if requests <= 2 {
			w.Header().Set("Retry-After", "0")
			if requests == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		fmt.Fprint(w, `{"items":[{"id":"lib"}]}`)
	}))
	defer s.Close()
	c, err := New(s.URL, "key", "primary")
	if err != nil {
		t.Fatal(err)
	}
	libs, err := c.Libraries(context.Background())
	if err != nil || requests != 3 || len(libs) != 1 || libs[0].ID != "lib" {
		t.Fatalf("retry: requests=%d libs=%+v err=%v", requests, libs, err)
	}
}

func TestGETRetryExhaustionAndCancellation(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusNotFound} {
		requests := 0
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(status)
		}))
		c, _ := New(s.URL, "key", "primary")
		_, err := c.Libraries(context.Background())
		want := 3
		if status == http.StatusNotFound {
			want = 1
		}
		if requests != want || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", status)) {
			t.Fatalf("status=%d attempts=%d err=%v", status, requests, err)
		}
		s.Close()
	}
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer s.Close()
	c, _ := New(s.URL, "key", "primary")
	started := time.Now()
	_, err := c.Libraries(context.Background())
	if requests.Load() != 1 || err == nil || !strings.Contains(err.Error(), "HTTP 429") || !strings.Contains(err.Error(), "retry later") || time.Since(started) > time.Second {
		t.Fatalf("long Retry-After retried or waited: requests=%d err=%v", requests.Load(), err)
	}
}

func TestGETRetryWaitIsCancelable(t *testing.T) {
	var requests atomic.Int32
	first := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(first)
		}
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer s.Close()
	c, _ := New(s.URL, "key", "primary")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-first; time.Sleep(30 * time.Millisecond); cancel() }()
	_, err := c.Libraries(ctx)
	if !errors.Is(err, context.Canceled) || requests.Load() != 1 {
		t.Fatalf("cancel: requests=%d err=%v", requests.Load(), err)
	}
}

func TestSiloCooldownSurvivesNewClient(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer s.Close()
	first, _ := New(s.URL, "key", "primary")
	if _, err := first.Libraries(context.Background()); err == nil || !strings.Contains(err.Error(), "retry later") {
		t.Fatalf("first request: %v", err)
	}
	second, _ := New(s.URL, "key", "primary")
	started := time.Now()
	if _, err := second.Libraries(context.Background()); err == nil || !strings.Contains(err.Error(), "retry later") {
		t.Fatalf("second request: %v", err)
	}
	if requests.Load() != 1 || time.Since(started) > time.Second {
		t.Fatalf("new client requested during cooldown: calls=%d elapsed=%s", requests.Load(), time.Since(started))
	}
}

func TestGETHonorsShortRetryAfter(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"items":[{"id":"lib"}]}`)
	}))
	defer s.Close()
	c, _ := New(s.URL, "key", "primary")
	started := time.Now()
	libs, err := c.Libraries(context.Background())
	if err != nil || requests.Load() != 2 || len(libs) != 1 || time.Since(started) < 900*time.Millisecond {
		t.Fatalf("short Retry-After was not honored: requests=%d elapsed=%v err=%v", requests.Load(), time.Since(started), err)
	}
}

func TestInventoryUsesCatalogMembershipAndEveryFilePage(t *testing.T) {
	pagesRead := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-Profile-Id") != "primary" {
			t.Error("missing explicit HTTP credentials")
		}
		switch r.URL.Path {
		case "/api/v2/catalog":
			fmt.Fprint(w, `{"items":[{"content_id":"series:a","type":"series"}]}`)
		case "/api/v2/catalog/items/series:a":
			fmt.Fprint(w, `{"content_id":"series:a","type":"series","title":"A","tmdb_id":"10"}`)
		case "/api/v2/catalog/series/series:a/seasons":
			fmt.Fprint(w, `{"items":[{"content_id":"season:a:2","season_number":2}]}`)
		case "/api/v2/catalog/series/series:a/seasons/2/episodes":
			fmt.Fprint(w, `{"items":[{"content_id":"episode:a:1","season_number":2,"episode_number":1,"files":[{"file_id":"1"},{"file_id":"2"}]}]}`)
		case "/api/v2/admin/items/series:a/files":
			pagesRead++
			if r.URL.Query().Get("cursor") == "" {
				fmt.Fprint(w, `{"items":[{"id":"1","library_id":"1","file_path":"/media/A/Season 02/1.mkv","observed_root_path":"/media/A","season_number":99}],"page":{"has_more":true,"next_cursor":"two"}}`)
			} else {
				fmt.Fprint(w, `{"items":[{"id":"2","library_id":"1","file_path":"/media/A/Season 02/2.mkv","observed_root_path":"/media/A","season_number":99}],"page":{"has_more":false}}`)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	c, e := New(s.URL, "key", "primary")
	if e != nil {
		t.Fatal(e)
	}
	inv, e := c.Inventory(context.Background(), Library{ID: "1", Type: "series", Paths: []string{"/media"}})
	if e != nil {
		t.Fatal(e)
	}
	if pagesRead != 2 || len(inv.Files) != 2 || inv.Files[0].Season != 2 || inv.Files[0].SeasonID != "season:a:2" {
		t.Fatalf("wrong joined inventory: %+v", inv)
	}
}
func TestRejectUnexpectedBoundedPaginationAndCredentialRedirect(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		t.Run(fmt.Sprint(redirect), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if redirect {
					http.Redirect(w, r, "https://example.invalid", 302)
					return
				}
				fmt.Fprint(w, `{"items":[{"id":"1"}],"page":{"has_more":true,"next_cursor":"same"}}`)
			}))
			defer s.Close()
			c, _ := New(s.URL, "secret", "p")
			_, e := c.Libraries(context.Background())
			if e == nil {
				t.Fatal("accepted unsafe/incomplete response")
			}
			var failed *RequestError
			if redirect && (!errors.As(e, &failed) || failed.Status != http.StatusFound) {
				t.Fatalf("redirect was followed: %v", e)
			}
		})
	}
}
func TestRejectRepeatedCursorOnPaginatedRoute(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Query().Get("limit") != "100" {
			t.Errorf("missing paginated collection limit: %s", r.URL)
		}
		fmt.Fprint(w, `{"items":[{"id":"one"}],"page":{"has_more":true,"next_cursor":"same"}}`)
	}))
	defer server.Close()
	client, err := New(server.URL, "key", "profile")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pages[Library](context.Background(), client, "/catalog", nil, true); err == nil || requests != 2 {
		t.Fatalf("repeated cursor was not refused after two pages: requests=%d err=%v", requests, err)
	}
}

func TestInventoryRefusesCatalogFileMissingFromSelectedLibrary(t *testing.T) {
	for _, tc := range []struct {
		name, kind, admin string
		refuse            bool
		files             int
	}{
		{"series missing page row", "series", "one", true, 0},
		// Silo lists every library's files unless catalog.scope_versions_to_library is on.
		{"series file stored in another library", "series", "foreign ID", false, 1},
		{"series file with no library", "series", "unowned ID", true, 0},
		{"series ignores unrelated foreign row", "series", "complete plus foreign", false, 2},
		{"movie missing version", "movie", "one", true, 0},
		{"movie version stored in another library", "movie", "foreign ID", false, 1},
		{"movie complete versions", "movie", "complete", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/v2/catalog/") && r.URL.Query().Get("library_id") != "selected" && !strings.Contains(r.URL.Path, "/admin/") {
					t.Errorf("catalog request was not scoped to selected library: %s", r.URL)
				}
				switch r.URL.Path {
				case "/api/v2/catalog":
					fmt.Fprintf(w, `{"items":[{"content_id":"item","type":%q}]}`, tc.kind)
				case "/api/v2/catalog/items/item":
					fmt.Fprintf(w, `{"content_id":"item","type":%q}`, tc.kind)
				case "/api/v2/catalog/series/item/seasons":
					fmt.Fprint(w, `{"items":[{"content_id":"season","season_number":1}]}`)
				case "/api/v2/catalog/series/item/seasons/1/episodes":
					fmt.Fprint(w, `{"items":[{"season_number":1,"episode_number":1,"files":[{"file_id":"one"}]},{"season_number":1,"episode_number":2,"files":[{"file_id":"two"}]}]}`)
				case "/api/v2/catalog/items/item/versions":
					fmt.Fprint(w, `{"items":[{"file_id":"one"},{"file_id":"two"}]}`)
				case "/api/v2/admin/items/item/files":
					first := `{"id":"one","library_id":"selected","file_path":"/media/Show/one.mkv"}`
					switch tc.admin {
					case "one":
						fmt.Fprintf(w, `{"items":[%s],"page":{"has_more":false}}`, first)
					case "foreign ID":
						fmt.Fprintf(w, `{"items":[%s,{"id":"two","library_id":"other","file_path":"/other/two.mkv"}],"page":{"has_more":false}}`, first)
					case "unowned ID":
						fmt.Fprintf(w, `{"items":[%s,{"id":"two","file_path":"/other/two.mkv"}],"page":{"has_more":false}}`, first)
					case "complete plus foreign":
						fmt.Fprintf(w, `{"items":[%s,{"id":"two","library_id":"selected","file_path":"/media/Show/two.mkv"},{"id":"foreign","library_id":"other","file_path":"/other/foreign.mkv"}],"page":{"has_more":false}}`, first)
					case "complete":
						fmt.Fprintf(w, `{"items":[%s,{"id":"two","library_id":"selected","file_path":"/media/Show/two.mkv"}],"page":{"has_more":false}}`, first)
					}
				default:
					t.Errorf("unexpected route %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client, err := New(server.URL, "key", "profile")
			if err != nil {
				t.Fatal(err)
			}
			inv, err := client.Inventory(context.Background(), Library{ID: "selected", Type: tc.kind})
			if err != nil {
				t.Fatal(err)
			}
			if got := inv.Refusals["item"] != ""; got != tc.refuse {
				t.Fatalf("refusal=%q, want refusal=%v", inv.Refusals["item"], tc.refuse)
			}
			if !tc.refuse && len(inv.Files) != tc.files {
				t.Fatalf("selected-library files = %d, want %d", len(inv.Files), tc.files)
			}
		})
	}
}

func TestCollectionQueryContractRejectsUnknownParameters(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		want := url.Values{}
		body := ""
		switch r.URL.Path {
		case "/api/v2/libraries":
			body = `{"items":[{"id":"series","type":"series"},{"id":"movie","type":"movie"}]}`
		case "/api/v2/catalog":
			lib := q.Get("library_id")
			if lib != "series" && lib != "movie" {
				http.Error(w, "unknown library", http.StatusUnprocessableEntity)
				return
			}
			want = url.Values{"library_id": {lib}, "sort": {"title"}, "limit": {"100"}}
			body = fmt.Sprintf(`{"items":[{"content_id":%q,"type":%q}],"page":{"has_more":false}}`, lib+"-item", lib)
		case "/api/v2/catalog/items/series-item":
			want = url.Values{"library_id": {"series"}}
			body = `{"content_id":"series-item","type":"series"}`
		case "/api/v2/catalog/items/movie-item":
			want = url.Values{"library_id": {"movie"}}
			body = `{"content_id":"movie-item","type":"movie"}`
		case "/api/v2/catalog/series/series-item/seasons":
			want = url.Values{"library_id": {"series"}}
			body = `{"items":[{"content_id":"season-1","season_number":1}]}`
		case "/api/v2/catalog/series/series-item/seasons/1/episodes":
			want = url.Values{"library_id": {"series"}}
			body = `{"items":[{"season_number":1,"episode_number":1,"files":[{"file_id":"episode-file"}]}]}`
		case "/api/v2/catalog/items/movie-item/versions":
			want = url.Values{"library_id": {"movie"}}
			body = `{"items":[{"file_id":"movie-file"}]}`
		case "/api/v2/admin/items/series-item/files":
			want = url.Values{"limit": {"100"}}
			body = `{"items":[{"id":"episode-file","library_id":"series","file_path":"/media/Show/ep.mkv"}],"page":{"has_more":false}}`
		case "/api/v2/admin/items/movie-item/files":
			want = url.Values{"limit": {"100"}}
			body = `{"items":[{"id":"movie-file","library_id":"movie","file_path":"/media/Movie/movie.mkv"}],"page":{"has_more":false}}`
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if !reflect.DeepEqual(q, want) {
			http.Error(w, fmt.Sprintf("unknown query parameters: got %v, want %v", q, want), http.StatusUnprocessableEntity)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	client, err := New(server.URL, "key", "profile")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Libraries(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"series", "movie"} {
		inv, err := client.Inventory(context.Background(), Library{ID: kind, Type: kind})
		if err != nil || len(inv.Files) != 1 || inv.Refusals[kind+"-item"] != "" {
			t.Fatalf("%s inventory: %+v, %v", kind, inv, err)
		}
	}
	ids, err := client.ItemIDs(context.Background(), Library{ID: "series", Type: "series"})
	if err != nil || !reflect.DeepEqual(ids, []string{"series-item"}) {
		t.Fatalf("item IDs: %v, %v", ids, err)
	}
	inv, err := client.InventoryItems(context.Background(), Library{ID: "movie", Type: "movie"}, []string{"movie-item"}, nil)
	if err != nil || len(inv.Items) != 1 || len(inv.Files) != 1 {
		t.Fatalf("listed inventory: %+v, %v", inv, err)
	}
}

func TestRequestScanPostsOncePerCall(t *testing.T) {
	var posts atomic.Int32
	status := http.StatusAccepted
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/scan" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		posts.Add(1)
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["library_id"] != "3" || body["path"] != "/media/Movie/theme-music/a.mp3" {
			t.Errorf("scan body %v, %v", body, err)
		}
		if r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-Profile-Id") != "profile" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("scan request headers")
		}
		w.WriteHeader(status)
		fmt.Fprint(w, `{"status":"accepted","mode":"file","library_id":"3"}`)
	}))
	defer s.Close()
	c, err := New(s.URL, "key", "profile")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RequestScan(context.Background(), "3", "/media/Movie/theme-music/a.mp3"); err != nil {
		t.Fatal(err)
	}
	status = http.StatusNotFound
	if err := c.RequestScan(context.Background(), "3", "/media/Movie/theme-music/a.mp3"); !errors.Is(err, ErrScanUnavailable) {
		t.Fatalf("missing route: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := c.RequestScan(context.Background(), "3", "/media/Movie/theme-music/a.mp3"); err == nil || errors.Is(err, ErrScanUnavailable) {
		t.Fatalf("server error: %v", err)
	}
	if posts.Load() != 3 {
		t.Fatalf("%d scan posts, want 3 without retries", posts.Load())
	}
}

func TestMissingProfileUsesPrimaryProfile(t *testing.T) {
	var lookups atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/profiles":
			lookups.Add(1)
			if r.Header.Get("X-Profile-Id") != "" {
				t.Error("profile lookup sent a profile")
			}
			fmt.Fprint(w, `{"items":[{"id":"child","is_primary":false},{"id":"main","is_primary":true}]}`)
		case "/api/v2/libraries":
			if r.Header.Get("X-Profile-Id") != "main" {
				t.Errorf("library read used profile %q", r.Header.Get("X-Profile-Id"))
			}
			fmt.Fprint(w, `{"items":[]}`)
		}
	}))
	defer s.Close()
	c, err := New(s.URL, "key", "")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := c.Libraries(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if lookups.Load() != 1 {
		t.Fatalf("%d profile lookups, want one", lookups.Load())
	}
}

func multiEpisodeServer(t *testing.T, seasonsJSON string, episodes map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/catalog":
			fmt.Fprint(w, `{"items":[{"content_id":"series:a","type":"series"}]}`)
		case "/api/v2/catalog/items/series:a":
			fmt.Fprint(w, `{"content_id":"series:a","type":"series","title":"A","tmdb_id":"10"}`)
		case "/api/v2/catalog/series/series:a/seasons":
			fmt.Fprint(w, seasonsJSON)
		case "/api/v2/admin/items/series:a/files":
			fmt.Fprint(w, `{"items":[{"id":"1","library_id":"1","file_path":"/media/A/Season 01/A S01E01-E02.mkv","observed_root_path":"/media/A"}]}`)
		default:
			if body, ok := episodes[r.URL.Path]; ok {
				fmt.Fprint(w, body)
				return
			}
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
}

func TestInventoryAcceptsMultiEpisodeFileInOneSeason(t *testing.T) {
	e1 := `{"content_id":"e1","season_number":1,"episode_number":1,"files":[{"file_id":"1"}]}`
	e2 := `{"content_id":"e2","season_number":1,"episode_number":2,"files":[{"file_id":"1"}]}`
	// Silo's row order must not decide which episode stands for the file.
	for name, rows := range map[string]string{"ascending": e1 + "," + e2, "descending": e2 + "," + e1} {
		t.Run(name, func(t *testing.T) {
			s := multiEpisodeServer(t, `{"items":[{"content_id":"season:a:1","season_number":1}]}`, map[string]string{
				"/api/v2/catalog/series/series:a/seasons/1/episodes": `{"items":[` + rows + `]}`,
			})
			defer s.Close()
			c, e := New(s.URL, "key", "primary")
			if e != nil {
				t.Fatal(e)
			}
			inv, e := c.Inventory(context.Background(), Library{ID: "1", Type: "series", Paths: []string{"/media"}})
			if e != nil {
				t.Fatalf("multi-episode file in one season must be accepted: %v", e)
			}
			if len(inv.Files) != 1 || inv.Files[0].Season != 1 || inv.Files[0].Episode != 1 {
				t.Fatalf("want one file filed under the lowest episode, got %+v", inv.Files)
			}
		})
	}
}

func TestInventoryRefusesFileClaimedByTwoSeasons(t *testing.T) {
	s := multiEpisodeServer(t, `{"items":[{"content_id":"season:a:1","season_number":1},{"content_id":"season:a:2","season_number":2}]}`, map[string]string{
		"/api/v2/catalog/series/series:a/seasons/1/episodes": `{"items":[{"content_id":"e1","season_number":1,"episode_number":1,"files":[{"file_id":"1"}]}]}`,
		"/api/v2/catalog/series/series:a/seasons/2/episodes": `{"items":[{"content_id":"e2","season_number":2,"episode_number":1,"files":[{"file_id":"1"}]}]}`,
	})
	defer s.Close()
	c, e := New(s.URL, "key", "primary")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.Inventory(context.Background(), Library{ID: "1", Type: "series", Paths: []string{"/media"}}); e == nil || !strings.Contains(e.Error(), "ambiguous episode file membership") {
		t.Fatalf("want ambiguous membership error, got %v", e)
	}
}

// The limits come from the configured profile, or the primary one, and a
// profile Silo does not list has none to report.
func TestProfileLimits(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/profiles" || r.Header.Get("X-Profile-Id") != "" {
			t.Errorf("unexpected request %s with profile %q", r.URL.Path, r.Header.Get("X-Profile-Id"))
		}
		fmt.Fprint(w, `{"items":[{"id":"child","name":"Kid","is_primary":false,"excluded_tags":["gore"],"max_content_rating":"PG","max_advisory_age":8},{"id":"main","name":"Main","is_primary":true,"excluded_tags":[],"max_content_rating":"","max_advisory_age":null}]}`)
	}))
	defer s.Close()
	for _, tc := range []struct {
		profile string
		ok      bool
		want    ProfileLimits
	}{
		{"", true, ProfileLimits{Name: "Main", ExcludedTags: []string{}}},
		{"child", true, ProfileLimits{Name: "Kid", ExcludedTags: []string{"gore"}, MaxContentRating: "PG", MaxAdvisoryAge: 8}},
		{"gone", false, ProfileLimits{}},
	} {
		c, err := New(s.URL, "key", tc.profile)
		if err != nil {
			t.Fatal(err)
		}
		got, ok, err := c.ProfileLimits(context.Background())
		if err != nil || ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("profile %q: %+v %v %v, want %+v %v", tc.profile, got, ok, err, tc.want, tc.ok)
		}
		if got.Any() != (tc.profile == "child") {
			t.Fatalf("profile %q: Any = %v", tc.profile, got.Any())
		}
	}
}

// itemServer lists n movies. fail answers a request itself and returns true
// to keep the default answer from being sent.
func itemServer(t *testing.T, n int, fail func(w http.ResponseWriter, r *http.Request) bool) *Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail(w, r) {
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/api/v2")
		parts := strings.Split(path, "/")
		switch {
		case path == "/catalog":
			var rows []string
			for i := range n {
				rows = append(rows, fmt.Sprintf(`{"content_id":"m%d","type":"movie","title":"Movie %d"}`, i, i))
			}
			fmt.Fprintf(w, `{"items":[%s],"page":{"has_more":false}}`, strings.Join(rows, ","))
		case strings.HasSuffix(path, "/files"):
			fmt.Fprintf(w, `{"items":[{"id":"f-%s","library_id":"lib","file_path":"/m/%s/a.mkv"}]}`, parts[3], parts[3])
		case strings.HasSuffix(path, "/versions"):
			fmt.Fprintf(w, `{"items":[{"file_id":"f-%s"}]}`, parts[3])
		default:
			fmt.Fprintf(w, `{"content_id":%q,"type":"movie","title":"Movie"}`, parts[3])
		}
	}))
	t.Cleanup(s.Close)
	c, err := New(s.URL, "key", "primary")
	if err != nil {
		t.Fatal(err)
	}
	c.SetTimeout(400 * time.Millisecond)
	return c
}

func TestTimeoutIsRetriedOnce(t *testing.T) {
	for _, slow := range []int32{1, 5} {
		var requests atomic.Int32
		c := itemServer(t, 1, func(w http.ResponseWriter, r *http.Request) bool {
			if requests.Add(1) <= slow {
				<-r.Context().Done()
				return true
			}
			return false
		})
		_, err := c.Detail(context.Background(), "m0", "lib")
		var failed *RequestError
		switch {
		case requests.Load() != 2:
			t.Fatalf("slow=%d: %d requests", slow, requests.Load())
		case slow == 1 && err != nil:
			t.Fatal(err)
		case slow == 5 && (!errors.As(err, &failed) || !failed.Transient || failed.Endpoint != "/catalog/items/m0" || !errors.Is(err, context.DeadlineExceeded)):
			t.Fatalf("exhausted: %v", err)
		}
	}
}

func TestInventoryLeavesOutUnreadItem(t *testing.T) {
	c := itemServer(t, 3, func(w http.ResponseWriter, r *http.Request) bool {
		// The last request for an item fails, after its details and files.
		if !strings.HasSuffix(r.URL.Path, "/m1/versions") {
			return false
		}
		<-r.Context().Done()
		return true
	})
	lib := Library{ID: "lib", Type: "movies"}
	inv, err := c.Inventory(context.Background(), lib)
	if err != nil || len(inv.Items) != 2 || len(inv.Files) != 2 || inv.Items[1].ID != "m2" {
		t.Fatalf("inventory %+v: %v", inv, err)
	}
	if len(inv.Unread) != 1 || inv.Unread[0].ID != "m1" || inv.Unread[0].Title != "Movie 1" || inv.Unread[0].Err.Endpoint != "/catalog/items/m1/versions" {
		t.Fatalf("unread %+v", inv.Unread)
	}
	inv, err = c.InventoryItems(context.Background(), lib, []string{"m1", "m2"}, nil)
	if err != nil || len(inv.Items) != 1 || len(inv.Unread) != 1 {
		t.Fatalf("listed items %+v: %v", inv, err)
	}
	// A single item read, which guards publication, still fails.
	if _, err = c.ItemInventory(context.Background(), lib, "m1"); err == nil {
		t.Fatal("unread item accepted")
	}
}

func TestInventoryStopsWhenSiloIsUnavailableOrRefuses(t *testing.T) {
	for _, status := range []int{0, http.StatusForbidden, http.StatusTooManyRequests} {
		var mu sync.Mutex
		items := map[string]bool{}
		c := itemServer(t, 30, func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.Contains(r.URL.Path, "/items/") {
				return false
			}
			mu.Lock()
			items[r.URL.Path] = true
			mu.Unlock()
			if status == 0 {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(status)
			return true
		})
		_, err := c.Inventory(context.Background(), Library{ID: "lib", Type: "movies"})
		mu.Lock()
		defer mu.Unlock()
		want := 1
		if status == 0 {
			want = maxUnreadInRow
		}
		if err == nil || len(items) != want {
			t.Fatalf("status %d: %d items tried, err %v", status, len(items), err)
		}
	}
}

// NewestItemIDs asks for the movies and series last added, stops when told
// to, and lists the whole library when Silo refuses the sort.
func TestNewestItemIDs(t *testing.T) {
	var refuse, inexact bool
	var asked []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("sort")+q.Get("cursor"))
		if q.Get("sort") == "title" {
			fmt.Fprint(w, `{"items":[{"content_id":"a","type":"movie"},{"content_id":"b","type":"series"},{"content_id":"book","type":"ebook"}],"page":{"has_more":false}}`)
			return
		}
		if refuse || q.Get("sort") != "-added_at" || q.Get("type") != "video" || q.Get("library_id") != "lib" || q.Get("limit") != "100" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if q.Get("cursor") == "" {
			fmt.Fprintf(w, `{"items":[{"content_id":"b","type":"series"}],"page":{"has_more":true,"next_cursor":"2"},"total":2,"total_exact":%t}`, !inexact)
			return
		}
		fmt.Fprint(w, `{"items":[{"content_id":"a","type":"movie"}],"page":{"has_more":false},"total":2,"total_exact":true}`)
	}))
	defer s.Close()
	c, err := New(s.URL, "key", "primary")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []struct {
		name            string
		enough          bool
		refuse, inexact bool
		ids, asked      []string
		all             bool
	}{
		{"stops", true, false, false, []string{"b"}, []string{"-added_at"}, false},
		{"reads on", false, false, false, []string{"b", "a"}, []string{"-added_at", "-added_at2"}, true},
		{"total not exact", true, false, true, []string{"b", "a"}, []string{"-added_at", "-added_at2"}, true},
		{"refused", true, true, false, []string{"a", "b"}, []string{"-added_at", "title"}, true},
	} {
		refuse, inexact, asked = v.refuse, v.inexact, nil
		ids, all, err := c.NewestItemIDs(context.Background(), Library{ID: "lib", Type: "mixed"}, func(page []string, total int) bool {
			if total != 2 || len(page) != 1 {
				t.Errorf("%s: asked about %v of %d", v.name, page, total)
			}
			return v.enough
		})
		if err != nil || all != v.all || !reflect.DeepEqual(ids, v.ids) || !reflect.DeepEqual(asked, v.asked) {
			t.Errorf("%s: %v, all %t, %v, asked %v", v.name, ids, all, err, asked)
		}
	}
}

func TestLibraryPathsAreNormalized(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"lib","paths":["/media/tv/","/media//anime","/media/movies"]}]}`)
	}))
	defer s.Close()
	c, err := New(s.URL, "key", "primary")
	if err != nil {
		t.Fatal(err)
	}
	libs, err := c.Libraries(context.Background())
	if err != nil || len(libs) != 1 || fmt.Sprint(libs[0].Paths) != "[/media/tv /media/anime /media/movies]" {
		t.Fatalf("libraries %+v, %v", libs, err)
	}
}
