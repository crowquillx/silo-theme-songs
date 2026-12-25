package pluginapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/crowquillx/silo-theme-songs/pkg/provider"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
)

// pageSilo serves library lists. While hung, it leaves requests unanswered
// until they are cancelled or release is called.
type pageSilo struct {
	*httptest.Server
	mu            sync.Mutex
	libs          []string // IDs, each also the library's name
	status        int      // answers every request when not 0
	held          chan struct{}
	calls, active atomic.Int32
}

func newPageSilo(t *testing.T, libs ...string) *pageSilo {
	p := &pageSilo{libs: libs}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.calls.Add(1)
		p.active.Add(1)
		defer p.active.Add(-1)
		p.mu.Lock()
		held, status := p.held, p.status
		p.mu.Unlock()
		if held != nil {
			select {
			case <-held:
			case <-r.Context().Done():
				return
			}
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		var items []string
		for _, id := range p.libs {
			items = append(items, fmt.Sprintf(`{"id":%q,"name":%q,"type":"movies","enabled":true}`, id, id))
		}
		fmt.Fprintf(w, `{"items":[%s]}`, strings.Join(items, ","))
	}))
	t.Cleanup(func() { p.CloseClientConnections(); p.Close() })
	return p
}

func (p *pageSilo) set(status int, libs ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status, p.libs = status, libs
}

func (p *pageSilo) hang() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held = make(chan struct{})
}

func (p *pageSilo) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.held)
	p.held = nil
}

func pageServer(t *testing.T, silo *pageSilo) (*Server, Config) {
	t.Helper()
	s, cfg := newTestServer(t, &fakeSilo{Server: silo.Server}, &fakeProvider{}, nil)
	s.pageWait, s.firstPageWait = 20*time.Millisecond, 40*time.Millisecond
	if e := s.ConfigureLocal(context.Background(), cfg); e != nil {
		t.Fatal(e)
	}
	return s, cfg
}

func getPage(t *testing.T, s *Server) string {
	t.Helper()
	start := time.Now()
	r, e := s.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: "/"})
	if e != nil || r.StatusCode != 200 {
		t.Errorf("page: %v %d", e, r.GetStatusCode())
	}
	if d := time.Since(start); d > interactiveTimeout/2 {
		t.Errorf("page took %v", d)
	}
	return string(r.GetBody())
}

func lists(body, id string) bool {
	return strings.Contains(body, `name="library" value="`+id+`"`)
}

func (s *Server) readingLibraries() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.libsRead != nil
}

const oldList = "may be out of date"

func TestPageWithHungSiloShowsOlderLibrariesAndLastRun(t *testing.T) {
	silo := newPageSilo(t, "films")
	s, _ := pageServer(t, silo)
	s.firstPageWait = time.Minute // a healthy Silo's first list is never cut off
	if body := getPage(t, s); !lists(body, "films") || strings.Contains(body, oldList) {
		t.Fatalf("live page: %s", body)
	}
	s.mu.Lock()
	s.report = Report{State: "complete", Mode: "sync", At: time.Now(), Downloaded: 7, Rows: []Row{{Item: "Some Film", Season: -1, Action: "downloaded"}}}
	s.progress = "Download: reading Films"
	s.mu.Unlock()
	silo.hang()
	calls := silo.calls.Load()
	var pages sync.WaitGroup
	for range 8 {
		pages.Go(func() {
			body := getPage(t, s)
			for _, want := range []string{oldList, "has not sent its library list yet", "7 themes downloaded", "Some Film", "Download: reading Films"} {
				if !strings.Contains(body, want) {
					t.Errorf("page lacks %q", want)
				}
			}
			if !lists(body, "films") {
				t.Error("page lacks the older list")
			}
		})
	}
	pages.Wait()
	getPage(t, s)
	if n := silo.calls.Load() - calls; n != 1 {
		t.Errorf("%d requests for 9 pages, want 1 shared", n)
	}
	// The read goes on and serves later pages.
	silo.set(0, "films", "shows")
	silo.release()
	eventually(t, "read ends", func() bool { return !s.readingLibraries() })
	silo.hang()
	if body := getPage(t, s); !lists(body, "shows") {
		t.Error("the finished read did not update the list")
	}
}

func TestFirstPageWithHungSiloLoads(t *testing.T) {
	silo := newPageSilo(t, "films")
	silo.hang()
	s, _ := pageServer(t, silo)
	body := getPage(t, s)
	if lists(body, "films") || !strings.Contains(body, "has not sent its library list yet") || !strings.Contains(body, `action="run"`) {
		t.Fatalf("first page: %s", body)
	}
	silo.release()
	eventually(t, "read ends", func() bool { return !s.readingLibraries() })
	if body := getPage(t, s); !lists(body, "films") {
		t.Fatal("no list once Silo answers")
	}
}

func TestPageNamesFailedLibraryRead(t *testing.T) {
	silo := newPageSilo(t, "films")
	silo.set(http.StatusUnauthorized)
	s, _ := pageServer(t, silo)
	s.pageWait, s.firstPageWait = time.Minute, time.Minute
	if body := getPage(t, s); !strings.Contains(body, "Cannot list libraries: GET /libraries: Silo read returned HTTP 401.") || strings.Contains(body, oldList) {
		t.Fatalf("failed first read: %s", body)
	}
	silo.set(0, "films")
	if body := getPage(t, s); !lists(body, "films") || strings.Contains(body, "Cannot list") {
		t.Fatal("no list after the failure")
	}
	silo.set(http.StatusUnauthorized)
	if body := getPage(t, s); !lists(body, "films") || !strings.Contains(body, "HTTP 401. This list is from ") {
		t.Fatalf("failed later read: %s", body)
	}
}

func TestRunSeedsPageLibraries(t *testing.T) {
	silo := newFakeSilo(t, "movies")
	s, cfg := newTestServer(t, silo, &fakeProvider{}, nil)
	s.pageWait = time.Millisecond
	if e := s.ConfigureLocal(context.Background(), cfg); e != nil {
		t.Fatal(e)
	}
	s.Execute(context.Background(), "preview", nil)
	silo.mu.Lock() // Silo answers nothing
	body := getPage(t, s)
	silo.mu.Unlock()
	if !lists(body, "lib") || !strings.Contains(body, oldList) {
		t.Fatalf("page after a run: %s", body)
	}
}

func TestNewSettingsDropPageLibraries(t *testing.T) {
	ctx := context.Background()
	first, second := newPageSilo(t, "first"), newPageSilo(t, "second")
	s, cfg := pageServer(t, first)
	s.firstPageWait = time.Minute
	getPage(t, s)
	first.hang()
	second.hang()
	if body := getPage(t, s); !lists(body, "first") {
		t.Fatal("no older list")
	}
	eventually(t, "read reaches Silo", func() bool { return first.active.Load() == 1 })
	s.firstPageWait = 20 * time.Millisecond

	cfg.BaseURL = second.URL
	if e := s.ConfigureLocal(ctx, cfg); e != nil {
		t.Fatal(e)
	}
	eventually(t, "the old server's read ends", func() bool { return first.active.Load() == 0 })
	if body := getPage(t, s); lists(body, "first") {
		t.Fatal("the old server's libraries show for the new one")
	}
	second.release()
	eventually(t, "read ends", func() bool { return !s.readingLibraries() })
	if body := getPage(t, s); !lists(body, "second") || lists(body, "first") {
		t.Fatal("wrong libraries for the new server")
	}

	cfg.APIKey = "another-secret"
	if e := s.ConfigureLocal(ctx, cfg); e != nil {
		t.Fatal(e)
	}
	if s.libs != nil || !s.libsAt.IsZero() {
		t.Fatal("list kept for a new key")
	}
	s.firstPageWait = time.Minute
	getPage(t, s)
	if e := s.configure(ctx, nil); e != nil {
		t.Fatal(e)
	}
	if s.libs != nil || lists(getPage(t, s), "second") {
		t.Fatal("list kept without settings")
	}
}

// A page caught by new settings neither fails nor shows the old list.
func TestNewSettingsDuringPage(t *testing.T) {
	silo := newPageSilo(t, "films")
	s, cfg := pageServer(t, silo)
	s.pageWait, s.firstPageWait = time.Minute, time.Minute
	getPage(t, s)
	silo.hang()
	body := make(chan string, 1)
	go func() { body <- getPage(t, s) }()
	eventually(t, "read reaches Silo", func() bool { return silo.active.Load() == 1 })
	if e := s.ConfigureLocal(context.Background(), cfg); e != nil {
		t.Fatal(e)
	}
	if b := <-body; lists(b, "films") || strings.Contains(b, "canceled") || !strings.Contains(b, "Reload the page") {
		t.Fatalf("page during new settings: %s", b)
	}
	// The client a page took before the change is not read again.
	old, _ := siloapi.New(silo.URL, "fixture-secret", "primary")
	calls := silo.calls.Load()
	if libs, _, problem := s.pageLibraries(context.Background(), old); libs != nil || problem == "" || silo.calls.Load() != calls {
		t.Fatal("read with a replaced client")
	}
}

func TestCloseEndsLibraryRead(t *testing.T) {
	silo := newPageSilo(t, "films")
	silo.hang()
	s, _ := pageServer(t, silo)
	getPage(t, s)
	eventually(t, "read reaches Silo", func() bool { return silo.active.Load() == 1 })
	s.mu.RLock()
	read := s.libsRead
	s.mu.RUnlock()
	start := time.Now()
	if e := s.Close(); e != nil {
		t.Fatal(e)
	}
	select {
	case <-read.done:
	case <-time.After(3 * time.Second):
		t.Fatal("read outlives Close")
	}
	if !errors.Is(read.err, context.Canceled) || time.Since(start) > 3*time.Second {
		t.Fatalf("read ended with %v after %v", read.err, time.Since(start))
	}
}

func TestPagesDuringNewSettings(t *testing.T) {
	silo := newPageSilo(t, "films")
	s, cfg := pageServer(t, silo)
	var pages sync.WaitGroup
	for range 4 {
		pages.Go(func() {
			for range 20 {
				getPage(t, s)
			}
		})
	}
	for range 10 {
		if e := s.ConfigureLocal(context.Background(), cfg); e != nil {
			t.Fatal(e)
		}
	}
	pages.Wait()
}

func TestSavingLibrariesReadsSiloAndKeepsUnseenOnes(t *testing.T) {
	ctx := context.Background()
	silo := newPageSilo(t, "a", "b")
	s, cfg := pageServer(t, silo)
	s.firstPageWait = time.Minute
	raw := map[string]any{"base_url": cfg.BaseURL, "api_key": cfg.APIKey, "profile_id": cfg.ProfileID, "state_dir": cfg.StateDir, "skip_library_ids": "hidden"}
	saved, e := parseSettings(raw)
	if e != nil {
		t.Fatal(e)
	}
	if e := s.ConfigureLocal(ctx, saved); e != nil {
		t.Fatal(e)
	}
	s.raw = raw
	if body := getPage(t, s); !strings.Contains(body, `name="shown" value="b"`) {
		t.Fatal("the form does not say which libraries it showed")
	}
	// The page showed a and b; Silo has two more by the time it is saved.
	silo.set(0, "a", "b", "new", "hidden")
	var stored map[string]any
	store := func(raw map[string]any) error { stored = raw; return nil }
	calls := silo.calls.Load()
	if e := s.applyLibraries(ctx, []string{"a"}, []string{"a", "b"}, store); e != nil {
		t.Fatal(e)
	}
	if silo.calls.Load() == calls {
		t.Fatal("saved without reading Silo")
	}
	if stored["skip_library_ids"] != "b, hidden" {
		t.Fatalf("skipped %v", stored["skip_library_ids"])
	}
	// The list just read serves the page Silo shows next.
	if s.libs == nil || !slices.ContainsFunc(s.libs, func(l siloapi.Library) bool { return l.ID == "new" }) {
		t.Fatal("list read for saving not kept")
	}
	// A form without the shown list skips everything unchecked, as before.
	if e := s.applyLibraries(ctx, []string{"a"}, nil, store); e != nil || stored["skip_library_ids"] != "b, new, hidden" {
		t.Fatalf("%v, skipped %v", e, stored["skip_library_ids"])
	}
	// An older list is never used to save.
	silo.set(http.StatusUnauthorized)
	stored = nil
	if e := s.applyLibraries(ctx, []string{"a"}, []string{"a"}, store); e == nil || stored != nil {
		t.Fatal("saved without Silo's list")
	}
}

func TestReportKeepsOnlyShownRows(t *testing.T) {
	r := Report{}
	for i := range 5000 {
		r.add(Row{Item: fmt.Sprint(i), Action: "discovered"})
	}
	r.Rows[4999].Action = "needs_review"
	r.finish()
	if len(r.Rows) != displayRows || r.Rows[0].Item != "4999" || r.Rows[1].Item != "0" || !r.Truncated || r.Summary[0].Count != 4999 {
		t.Fatalf("%d rows, first %+v", len(r.Rows), r.Rows[0])
	}
	if cap(r.Rows) > 2*displayRows {
		t.Fatalf("the report holds %d rows in memory", cap(r.Rows))
	}
}

// A page's read can start before a run's and end after it. Its list is the
// older one then.
func TestSlowPageReadKeepsNewerLibraries(t *testing.T) {
	var s Server
	early := time.Now().UTC()
	late := early.Add(time.Second)
	s.keepLibrariesLocked([]siloapi.Library{{ID: "new"}}, late)
	s.keepLibrariesLocked([]siloapi.Library{{ID: "old"}}, early)
	if len(s.libs) != 1 || s.libs[0].ID != "new" || !s.libsAt.Equal(late) {
		t.Fatalf("kept %+v of %v", s.libs, s.libsAt)
	}
}

func TestNewItemsShowReviewCandidatesAndNotices(t *testing.T) {
	s := New(nil, nil, nil)
	s.newReport = Report{At: time.Now(), Mode: "sync", Notices: []string{"A notice."}, Truncated: true, Rows: []Row{{Item: "Film", Season: -1, Action: "needs_review", Candidates: []provider.ReviewCandidate{{ID: "abc", Title: "Main theme", URL: "https://www.youtube.com/watch?v=abc"}}}}}
	body := getPage(t, s)
	for _, want := range []string{`<a href="https://www.youtube.com/watch?v=abc"`, "Main theme", "<p>A notice.</p>", "This page shows 1,000 rows"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}
