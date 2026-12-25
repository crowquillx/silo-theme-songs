package pluginapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"github.com/crowquillx/silo-theme-songs/pkg/siloapi"
	"google.golang.org/protobuf/types/known/structpb"
)

// interactiveTimeout bounds Silo reads an administrator waits for, whatever
// the timeout for runs.
const interactiveTimeout = 10 * time.Second

// pageLibrary is one row of the status page's library list.
type pageLibrary struct {
	ID, Name, Type string
	Selected       bool
	Enabled        bool
}

type pageData struct {
	PluginID   string
	Setup      string
	DryRun     bool
	Progress   string
	Libraries  []pageLibrary
	LibraryErr string
	// LibraryNote says why Libraries is an older list, and how old.
	LibraryNote string
	Report      Report
	NewReport   *Report
	Saved       string
	// Theme is the host theme name to carry in the page's form actions and
	// Scheme the palette it selects. Both are empty or come from pageSchemes.
	Theme, Scheme string
}

// pageSchemes maps the theme names Silo's web client sends in the theme query
// parameter to a palette. Silo now has one theme, midnight-cinema; earlier
// versions offered the others. Only these names reach the page or a redirect.
var pageSchemes = map[string]string{
	"midnight-cinema":  "dark",
	"cobalt-studio":    "dark",
	"oxblood-noir":     "dark",
	"evergreen-studio": "dark",
	"cinema-light":     "light",
}

// pageTheme returns the request's theme name when it is a known one.
func pageTheme(req *pluginv1.HandleHTTPRequest) string {
	if theme := query(req.GetQuery(), "theme"); pageSchemes[theme] != "" {
		return theme
	}
	return ""
}

// pageURL is the status page's address relative to a posted route, so it
// stays on the plugin's page whatever prefix Silo serves it at.
func pageURL(theme, saved string) string {
	q := url.Values{}
	if saved != "" {
		q.Set("saved", saved)
	}
	if theme != "" {
		q.Set("theme", theme)
	}
	if len(q) == 0 {
		return "./"
	}
	return "./?" + q.Encode()
}

// The page is light unless the host theme is dark or, without a known host
// theme, the browser prefers dark. In both palettes text has a contrast of at
// least 7:1 on its background, links 6:1, and button edges and box markers
// 3:1. color-scheme makes the browser draw checkboxes to match.
const (
	lightCSS = `color-scheme:light;--bg:#fafafa;--fg:#20242b;--surface:#fff;--line:#ddd;--muted:#555;--link:#0b57d0;--edge:#888;--warn:#b54708;--good:#067647;--primary:#20242b;--on-primary:#fff`
	darkCSS  = `color-scheme:dark;--bg:#141417;--fg:#e8e8ec;--surface:#1c1c20;--line:#3a3a42;--muted:#b4b4be;--link:#8ab4f8;--edge:#8a8a94;--warn:#f79009;--good:#32d583;--primary:#e8e8ec;--on-primary:#141417`
	pageCSS  = `:root{` + lightCSS + `}@media (prefers-color-scheme:dark){:root:not([data-theme]){` + darkCSS + `}}:root[data-theme=dark]{` + darkCSS + `}body{font:16px system-ui,sans-serif;line-height:1.5;max-width:1200px;margin:32px auto;padding:0 24px;color:var(--fg);background:var(--bg)}h1{font-size:28px}h2{font-size:20px;margin-top:32px}a{color:var(--link)}table{border-collapse:collapse;width:100%;background:var(--surface)}th,td{text-align:left;vertical-align:top;padding:12px;border-bottom:1px solid var(--line)}th{font-weight:600}code{overflow-wrap:anywhere}p,ul{max-width:75ch}small{color:var(--muted)}.box{background:var(--surface);border:1px solid var(--line);border-left:4px solid var(--warn);padding:12px 16px;margin:16px 0}.ok{border-left-color:var(--good)}form{display:inline}button{font:inherit;padding:6px 14px;margin:4px 8px 4px 0;border:1px solid var(--edge);border-radius:6px;background:var(--surface);color:var(--fg);cursor:pointer}button.primary{background:var(--primary);color:var(--on-primary);border-color:var(--primary)}label{display:block;padding:4px 0}`
)

var page = template.Must(template.New("status").Parse(`<!doctype html><html lang="en"{{if .Scheme}} data-theme="{{.Scheme}}"{{end}}><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Theme Songs</title><style>` + pageCSS + `</style>
<h1>Theme Songs</h1>
<p><a href="/admin/plugins/{{.PluginID}}">Settings</a> · <a href="/admin/tasks">Scheduled Tasks</a> · <a href="/">Back to Silo</a></p>
{{if .Setup}}<div class="box"><strong>Setup needed.</strong> {{.Setup}}{{if eq .Setup "Create an API key in Administration → API Keys, paste it into Silo API key in this plugin's settings and save."}} <a href="/admin/api-keys">Open API Keys</a> · <a href="/admin/plugins/{{.PluginID}}">Open settings</a>{{end}}</div>{{end}}
{{if .Saved}}<div class="box ok">{{.Saved}}</div>{{end}}
{{if not .Setup}}<p>Theme Songs runs after Silo scans a library with new items, and on the schedule of Download Theme Songs in <a href="/admin/tasks">Scheduled Tasks</a>, which is every day at 04:37 unless you change it.{{if .DryRun}} <strong>Dry run is on</strong>, so runs only list what they would download; turn it off in Settings to download.{{end}}</p>
<form method="post" action="run{{if .Theme}}?theme={{.Theme}}{{end}}"><input type="hidden" name="mode" value="sync"><button class="primary" type="submit">{{if .DryRun}}Run dry run now{{else}}Download now{{end}}</button></form>{{if not .DryRun}}<form method="post" action="run{{if .Theme}}?theme={{.Theme}}{{end}}"><input type="hidden" name="mode" value="preview"><button type="submit">Preview</button></form>{{end}}{{end}}
{{if .Progress}}<p><strong>Running.</strong> {{.Progress}}. Reload for updates.</p>{{end}}
{{if .Libraries}}<h2>Libraries</h2><form method="post" action="libraries{{if .Theme}}?theme={{.Theme}}{{end}}"><p>Theme Songs uses the checked libraries. New libraries are checked automatically.</p>{{if .LibraryNote}}<div class="box">{{.LibraryNote}}</div>{{end}}{{range .Libraries}}<input type="hidden" name="shown" value="{{.ID}}"><label><input type="checkbox" name="library" value="{{.ID}}"{{if .Selected}} checked{{end}}> {{.Name}} <small>{{.Type}}, ID {{.ID}}{{if not .Enabled}}, disabled{{end}}</small></label>{{end}}<button type="submit">Save libraries</button></form>{{else if .LibraryErr}}<h2>Libraries</h2><p>{{.LibraryErr}}</p>{{end}}
{{with .Report}}{{if .Mode}}<h2>Last run</h2>
<p>State: {{.State}}{{if .Partial}}, partial run{{end}}{{if .Mode}} ({{.Mode}}, {{.At.Format "2006-01-02 15:04 MST"}}){{end}}. {{.Downloaded}} themes downloaded.</p>
{{range .Errors}}<div class="box">{{.}}</div>{{end}}{{range .Notices}}<p>{{.}}</p>{{end}}
{{if .Summary}}<h2>Summary</h2><table><thead><tr><th>Count</th><th>Action</th><th>Reason</th></tr></thead><tbody>{{range .Summary}}<tr><td>{{.Count}}</td><td>{{.Action}}</td><td><small>{{.Reason}}</small></td></tr>{{end}}</tbody></table>{{end}}{{end}}{{end}}
{{with .NewReport}}<h2>New items, {{.At.Format "2006-01-02 15:04 MST"}}</h2><p>State: {{.State}}{{if .Partial}}, partial run{{end}}. {{.Downloaded}} themes downloaded.</p>{{range .Errors}}<div class="box">{{.}}</div>{{end}}{{if .Rows}}<table><thead><tr><th>Item / season</th><th>Theme and source</th><th>Destination</th><th>Action</th></tr></thead><tbody>{{range .Rows}}<tr><td>{{.Item}}{{if ge .Season 0}}<br><small>Season {{.Season}}</small>{{end}}</td><td>{{.Theme}}<br><small>{{.Source}}</small></td><td><code>{{.Destination}}</code></td><td>{{.Action}}<br><small>{{.Reason}}{{if .NextTry}}. Next try: {{.NextTry}} (UTC){{end}}</small></td></tr>{{end}}</tbody></table>{{end}}{{end}}
{{with .Report}}{{if .Rows}}<h2>Items</h2><table><thead><tr><th>Item / season</th><th>Theme and source</th><th>Destination</th><th>Action</th></tr></thead><tbody>{{range .Rows}}<tr><td>{{.Item}}{{if ge .Season 0}}<br><small>Season {{.Season}}</small>{{end}}</td><td>{{.Theme}}<br><small>{{.Source}}</small></td><td><code>{{.Destination}}</code></td><td>{{.Action}}<br><small>{{.Reason}}{{if .NextTry}}. Next try: {{.NextTry}} (UTC){{end}}</small>{{range .Candidates}}<br><a href="{{.URL}}" target="_blank" rel="noopener noreferrer">{{.Title}}</a> <small>{{.Channel}} (score {{.Score}})</small>{{end}}</td></tr>{{end}}</tbody></table>{{if .Truncated}}<p>This page shows 1,000 rows, problems and planned downloads first. The summary counts every item.</p>{{end}}{{end}}{{end}}
</html>`))

// statusJSON is the /status response.
type statusJSON struct {
	Report
	Progress  string  `json:"progress,omitempty"`
	Setup     string  `json:"setup,omitempty"`
	NewReport *Report `json:"new_items_report,omitempty"`
}

func (s *Server) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	s.activate()
	theme := pageTheme(req)
	switch {
	case req.GetMethod() == "GET" && req.GetPath() == "/status":
		s.mu.RLock()
		out := statusJSON{Report: s.report, Progress: s.progress, Setup: errorText(s.configErr)}
		if !s.newReport.At.IsZero() {
			r := s.newReport
			out.NewReport = &r
		}
		s.mu.RUnlock()
		b, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		return response(200, "application/json", b), nil
	case req.GetMethod() == "GET" && req.GetPath() == "/":
		return s.renderPage(ctx, query(req.GetQuery(), "saved"), theme)
	case req.GetMethod() == "POST" && req.GetPath() == "/run":
		form, _ := url.ParseQuery(string(req.GetBody()))
		mode := form.Get("mode")
		if mode != "sync" && mode != "preview" {
			return response(400, "text/plain; charset=utf-8", []byte("unknown run mode")), nil
		}
		s.mu.RLock()
		configured := s.general != nil
		s.mu.RUnlock()
		if configured {
			s.start(mode, nil, true)
		}
		return redirect(pageURL(theme, "")), nil
	case req.GetMethod() == "POST" && req.GetPath() == "/libraries":
		form, _ := url.ParseQuery(string(req.GetBody()))
		if err := s.saveLibraries(ctx, form["library"], form["shown"]); err != nil {
			return response(409, "text/plain; charset=utf-8", []byte(err.Error())), nil
		}
		return redirect(pageURL(theme, "libraries")), nil
	case req.GetPath() == "/" || req.GetPath() == "/status" || req.GetPath() == "/run" || req.GetPath() == "/libraries":
		return &pluginv1.HandleHTTPResponse{StatusCode: 405}, nil
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: 404}, nil
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func query(q *structpb.Struct, key string) string {
	switch v := q.GetFields()[key].GetKind().(type) {
	case *structpb.Value_StringValue:
		return v.StringValue
	case *structpb.Value_ListValue:
		if values := v.ListValue.GetValues(); len(values) > 0 {
			return values[0].GetStringValue()
		}
	}
	return ""
}

func response(status int32, contentType string, body []byte) *pluginv1.HandleHTTPResponse {
	return &pluginv1.HandleHTTPResponse{StatusCode: status, Headers: map[string]string{"Content-Type": contentType, "Cache-Control": "no-store", "Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'self'", "X-Content-Type-Options": "nosniff"}, Body: body}
}

// redirect answers a form post with a location from pageURL.
func redirect(location string) *pluginv1.HandleHTTPResponse {
	return &pluginv1.HandleHTTPResponse{StatusCode: 303, Headers: map[string]string{"Location": location, "Cache-Control": "no-store"}}
}

func (s *Server) renderPage(ctx context.Context, saved, theme string) (*pluginv1.HandleHTTPResponse, error) {
	s.mu.RLock()
	data := pageData{Theme: theme, Scheme: pageSchemes[theme], PluginID: s.manifest.GetPluginId(), Setup: errorText(s.configErr), DryRun: s.cfg.dryRun(), Progress: s.progress, Report: s.report}
	if !s.newReport.At.IsZero() && s.newReport.At.After(s.report.At) {
		r := s.newReport
		data.NewReport = &r
	}
	cfg, api := s.cfg, s.client
	s.mu.RUnlock()
	if saved == "libraries" {
		data.Saved = "Libraries saved. The next run uses them."
	}
	if api != nil {
		libs, at, problem := s.pageLibraries(ctx, api)
		for _, l := range libs {
			if siloapi.Eligible(l) {
				data.Libraries = append(data.Libraries, pageLibrary{ID: l.ID, Name: l.Name, Type: l.Type, Selected: cfg.selected(l), Enabled: l.Enabled})
			}
		}
		switch {
		case len(data.Libraries) == 0 && problem != "":
			data.LibraryErr = problem
		case len(data.Libraries) == 0:
			data.LibraryErr = "Silo has no movie or series libraries yet."
		case problem != "":
			data.LibraryNote = problem + " This list is from " + at.Format("2006-01-02 15:04 MST") + " and may be out of date."
		}
	}
	var buf bytes.Buffer
	if err := page.Execute(&buf, data); err != nil {
		return nil, err
	}
	return response(200, "text/html; charset=utf-8", buf.Bytes()), nil
}

// libraryRead is a read of Silo's library list that page requests share. libs
// and err are set before done is closed.
type libraryRead struct {
	done   chan struct{}
	cancel context.CancelFunc
	libs   []siloapi.Library
	err    error
}

// pageLibraries lists Silo's libraries for the page, which must not wait long
// for them: it also shows the last run and progress. When Silo is slow, it
// returns the last list read, if any, with the time of that read and the
// problem to show. The read goes on for the next page request. Pages share one
// read, so reloading does not send Silo more requests.
func (s *Server) pageLibraries(ctx context.Context, api *siloapi.Client) (libs []siloapi.Library, at time.Time, problem string) {
	const waiting = "Silo has not sent its library list yet. Reload the page to try again."
	s.mu.Lock()
	if s.client != api {
		// The settings changed since the page read them.
		s.mu.Unlock()
		return nil, time.Time{}, waiting
	}
	read := s.libsRead
	if read == nil {
		read = s.readLibrariesLocked()
	}
	last, lastAt, wait := s.libs, s.libsAt, s.pageWait
	s.mu.Unlock()
	if lastAt.IsZero() {
		wait = s.firstPageWait
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-read.done:
	case <-t.C:
		return last, lastAt, waiting
	case <-ctx.Done():
		return last, lastAt, waiting
	}
	switch {
	case errors.Is(read.err, context.Canceled):
		// New settings ended the read, so the last list may be another
		// server's.
		return nil, time.Time{}, waiting
	case read.err != nil:
		return last, lastAt, "Cannot list libraries: " + read.err.Error() + "."
	}
	return read.libs, time.Now().UTC(), ""
}

// readLibrariesLocked starts a read of the library list in the background. It
// ends after interactiveTimeout, or when the settings change or the plugin
// closes. The caller holds s.mu.
func (s *Server) readLibrariesLocked() *libraryRead {
	ctx, cancel := context.WithTimeout(s.jobCtx, interactiveTimeout)
	read := &libraryRead{done: make(chan struct{}), cancel: cancel}
	s.libsRead = read
	api, started := s.client, time.Now().UTC()
	go func() {
		defer cancel()
		read.libs, read.err = api.Libraries(ctx)
		s.mu.Lock()
		// dropLibrariesLocked may have ended this read for another server's.
		if s.libsRead == read {
			s.libsRead = nil
			if read.err == nil {
				s.keepLibrariesLocked(read.libs, started)
			}
		}
		s.mu.Unlock()
		close(read.done)
	}()
	return read
}

// keepLibrariesLocked keeps a library list for the page, unless the one it has
// is from a read that started later. The caller holds s.mu.
func (s *Server) keepLibrariesLocked(libs []siloapi.Library, started time.Time) {
	if !started.Before(s.libsAt) {
		s.libs, s.libsAt = libs, started
	}
}

// dropLibrariesLocked forgets the library list and ends a read of it, so the
// page never shows one server's libraries for another. The caller holds s.mu.
func (s *Server) dropLibrariesLocked() {
	s.libs, s.libsAt = nil, time.Time{}
	if s.libsRead != nil {
		s.libsRead.cancel()
		s.libsRead = nil
	}
}

// saveLibraries stores the checked libraries. It saves the unchecked ones as
// skipped and clears the only-these list, so libraries added later are used.
// shown lists the libraries the submitted page had.
func (s *Server) saveLibraries(ctx context.Context, checked, shown []string) error {
	host := sdkruntime.Host()
	if host == nil {
		return errors.New("Silo is not connected to the plugin; reload and try again")
	}
	return s.applyLibraries(ctx, checked, shown, func(raw map[string]any) error {
		return host.SetGlobalConfigEntry(ctx, "settings", raw)
	})
}

// applyLibraries is saveLibraries with the call that stores the settings. It
// always reads the library list from Silo.
func (s *Server) applyLibraries(ctx context.Context, checked, shown []string, store func(raw map[string]any) error) error {
	s.mu.RLock()
	api, old, raw := s.client, s.cfg, maps.Clone(s.raw)
	s.mu.RUnlock()
	if api == nil {
		return errors.New("save an API key in the plugin's settings first")
	}
	libsCtx, cancelLibs := context.WithTimeout(ctx, interactiveTimeout)
	defer cancelLibs()
	started := time.Now().UTC()
	libs, err := api.Libraries(libsCtx)
	if err != nil {
		return err
	}
	var skipped []string
	for _, l := range libs {
		if !siloapi.Eligible(l) || slices.Contains(checked, l.ID) {
			continue
		}
		// A library missing from an older list was not unchecked, so it keeps
		// its setting.
		if len(shown) > 0 && !slices.Contains(shown, l.ID) && old.selected(l) {
			continue
		}
		skipped = append(skipped, l.ID)
	}
	if raw == nil {
		raw = map[string]any{}
	}
	delete(raw, "library_ids")
	raw["skip_library_ids"] = strings.Join(skipped, ", ")
	cfg, err := parseSettings(raw)
	if err != nil {
		return err
	}
	if err := store(raw); err != nil {
		return err
	}
	// Silo saves the entry without restarting the plugin, so apply it here.
	setupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.ConfigureLocal(setupCtx, cfg); err != nil {
		return err
	}
	s.mu.Lock()
	s.raw = raw
	// The new settings dropped the list. The one just read is still right
	// when they are for the same server and account.
	if s.cfg.siloURL == old.siloURL && s.cfg.APIKey == old.APIKey && s.cfg.ProfileID == old.ProfileID {
		s.keepLibrariesLocked(libs, started)
	}
	s.mu.Unlock()
	return nil
}
