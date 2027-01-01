package handlers

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/app/handlers/dashboard"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

const (
	// maxMachinePage is far more than the one HTML file of a host's page needs.
	maxMachinePage = 4 << 20
	// machineConnectTimeout is for a host that is switched off, whose page somebody waits for.
	machineConnectTimeout = 5 * time.Second
)

// machineStorage gives the page of each machine its own part of the browser's storage. They
// all have the same address but for the path, and would share chats, settings and a typed-in key.
//
//go:embed machine_storage.js
var machineStorage string

// machineRequestHeaders are all that a host gets of a visitor's request. What the visitor is
// logged in with here is not for the host, and neither is a key for another one.
var machineRequestHeaders = []string{"Accept", "Accept-Language", "Content-Type", "If-None-Match", "If-Modified-Since", "Range"}

// machineResponseHeaders are all that a visitor gets of the host's answer. A cookie would be one
// of this address.
var machineResponseHeaders = []string{
	"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Content-Disposition",
	"Cache-Control", "Etag", "Last-Modified", "Retry-After",
}

var htmlHead = regexp.MustCompile(`(?i)<head(\s[^>]*)?>`)

type machinePageContextKey struct{}

// machinePage is what a request was found to be for.
type machinePage struct {
	endpoint *domain.Endpoint
	rest     string
}

func withMachine(ctx context.Context, endpoint *domain.Endpoint, rest string) context.Context {
	return context.WithValue(ctx, machinePageContextKey{}, machinePage{endpoint: endpoint, rest: rest})
}

func machineFrom(ctx context.Context) (endpoint *domain.Endpoint, rest string) {
	page, _ := ctx.Value(machinePageContextKey{}).(machinePage)
	return page.endpoint, page.rest
}

// machinePages serves the pages of this Olla's own hosts at /NAME/, for those who may see the
// dashboard. It stands before the routes, and only for paths that none of them has.
type machinePages struct {
	app   *Application
	proxy *httputil.ReverseProxy
	// taken are the first parts of the paths of all routes.
	taken map[string]struct{}
	// stopping ends with the program.
	stopping context.Context //nolint:containedctx // it outlives every request, and ends them
	stop     context.CancelFunc
	// open are the requests that are running.
	open   map[*openPage]struct{}
	openMu sync.Mutex
}

type openPage struct {
	request *http.Request
	end     func()
}

// keep notes a request until forget is called.
func (m *machinePages) keep(r *http.Request, end func()) (forget func()) {
	page := &openPage{request: r, end: end}
	m.openMu.Lock()
	m.open[page] = struct{}{}
	m.openMu.Unlock()
	// The clients may have changed since this one was let in.
	if !m.mayOpen(r) {
		end()
	}
	return func() {
		m.openMu.Lock()
		delete(m.open, page)
		m.openMu.Unlock()
	}
}

// recheck ends the requests of visitors who may no longer open the pages, once the clients have
// changed. A stream there lasts as long as the page is open, which may be for days.
func (m *machinePages) recheck() {
	m.openMu.Lock()
	defer m.openMu.Unlock()
	for page := range m.open {
		if !m.mayOpen(page.request) {
			page.end()
		}
	}
}

// withoutTrace hides the trace by which ReverseProxy passes on what a host sends ahead of its
// answer. That would reach the visitor with all of its headers.
type withoutTrace struct{ context.Context }

func (c withoutTrace) Value(key any) any {
	value := c.Context.Value(key)
	if _, ok := value.(*httptrace.ClientTrace); ok {
		return nil
	}
	return value
}

type machineTransport struct{ http.RoundTripper }

func (t machineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.RoundTripper.RoundTrip(r.WithContext(withoutTrace{r.Context()}))
}

func newMachinePages(a *Application) *machinePages {
	// What may be a route in another configuration is no name in this one either.
	taken := map[string]struct{}{"olla": {}, "internal": {}, "v1": {}, "health": {}, "version": {}}
	for route := range a.routeRegistry.GetRoutes() {
		first, _, _ := strings.Cut(strings.TrimPrefix(route, "/"), "/")
		taken[first] = struct{}{}
	}
	m := &machinePages{app: a, taken: taken, open: make(map[*openPage]struct{})}
	m.stopping, m.stop = context.WithCancel(context.Background())
	if a.Config.Dashboard.Enabled {
		addresses, login := "nobody", "nobody"
		if a.Config.Dashboard.MachinePages.ForAddresses() {
			addresses = strings.Join(a.Config.Dashboard.AccessPolicy.AllowedCIDRs, ", ")
			if a.Config.Dashboard.FollowsClients() {
				addresses += ", and the networks that need no key, if there are any"
			}
		}
		if a.Config.Dashboard.ViewerKeyFile != "" && a.Config.Dashboard.MachinePages.ForViewerKey() {
			login = "everybody"
		}
		a.logger.Info("Who may use the hosts' own pages, with chats, models and settings", "from_addresses", addresses, "with_viewer_key", login)
	}
	m.proxy = &httputil.ReverseProxy{
		Rewrite:        m.rewrite,
		ModifyResponse: m.modify,
		ErrorHandler:   m.unreachable,
		FlushInterval:  -1,                         // answers are streams
		ErrorLog:       log.New(io.Discard, "", 0), // of visitors who close the page in the middle of one
		Transport: machineTransport{&http.Transport{
			DialContext:         (&net.Dialer{Timeout: machineConnectTimeout}).DialContext,
			TLSHandshakeTimeout: machineConnectTimeout,
			IdleConnTimeout:     time.Minute,
			MaxIdleConnsPerHost: 8,
			// The page is changed on its way, and a stream must not wait to be compressed.
			DisableCompression: true,
		}},
	}
	return m
}

// mayOpen reports whether the visitor of r may open the pages of machines: everybody who may
// see the dashboard, unless the config says otherwise for the way they come in.
func (m *machinePages) mayOpen(r *http.Request) bool {
	cfg := &m.app.Config.Dashboard
	if dashboard.IsViewer(r.Context()) {
		return cfg.Enabled && cfg.MachinePages.ForViewerKey()
	}
	return cfg.MachinePages.ForAddresses() && dashboard.PermitsVisitor(*cfg, r)
}

// pathOf returns where the page of endpoint is, or "" if it has none here.
func (m *machinePages) pathOf(endpoint *domain.Endpoint) string {
	name := endpoint.Name
	if endpoint.Type != constants.ProviderTypeSaguaro || endpoint.Peer || endpoint.URL == nil ||
		name == "" || name == "." || name == ".." || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == '/' || r == '\\' || r == 0x7f }) {
		return ""
	}
	if _, ok := m.taken[name]; ok {
		return ""
	}
	return "/" + url.PathEscape(name) + "/"
}

// find returns the endpoint whose page r asks for, and the path below it. slash is false if only
// the slash after the name is missing.
func (m *machinePages) find(r *http.Request) (endpoint *domain.Endpoint, rest string, slash bool) {
	first, rest, slash := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	name, err := url.PathUnescape(first)
	if err != nil || name == "" {
		return nil, "", false
	}
	all, err := m.app.repository.GetAll(r.Context())
	if err != nil {
		return nil, "", false
	}
	for _, e := range all {
		if e.Name != name || m.pathOf(e) == "" {
			continue
		}
		if endpoint != nil {
			return nil, "", false // without clients, names need not be unique
		}
		endpoint = e
	}
	return endpoint, rest, slash
}

// plainMachinePath refuses what a host may read as another path than this Olla does. Saguaro's page
// needs none of it.
func plainMachinePath(path string) bool {
	if strings.ContainsAny(path, "%\\;") || strings.Contains(path, "//") || strings.HasPrefix(path, "/") {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// serve answers r if it is for the page of a machine and the visitor may open that. Otherwise
// it does nothing and returns false, so that nobody else learns which machines there are.
func (m *machinePages) serve(w http.ResponseWriter, r *http.Request) bool {
	if !m.mayOpen(r) {
		return false
	}
	endpoint, rest, slash := m.find(r)
	if endpoint == nil {
		return false
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Without HTTPS only this tells requests of the page from those of other sites.
	w.Header().Set("Referrer-Policy", "same-origin")
	if !slash {
		if !isRead(r) {
			return false
		}
		// The page names its files relative to its own address. Relative here as well, since a
		// proxy may have put something before it.
		target := "./" + url.PathEscape(endpoint.Name) + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return true
	}
	if !plainMachinePath(rest) {
		http.NotFound(w, r)
		return true
	}
	// Another site's page may lead to this one, but not read or change anything with the
	// visitor's login.
	if (rest != "" || !isRead(r)) && !fromOwnPage(r) {
		m.app.noteRejected(r, "", http.StatusForbidden, "not from the machine's own page")
		writeMachineError(w, http.StatusForbidden, "this request did not come from the machine's own page")
		return true
	}
	if limit := m.app.Config.Server.RequestLimits.MaxBodySize; limit > 0 && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	// An answer may take as long as it likes, whatever the limit for others is.
	control := http.NewResponseController(w)
	_ = control.SetWriteDeadline(time.Time{})
	_ = control.SetReadDeadline(time.Time{})

	if !isRead(r) {
		m.app.logger.Info("Request through a host's page", "visitor", machineVisitor(r), "endpoint", endpoint.Name, "method", r.Method, "path", "/"+rest)
	}

	// These do not get the time that other requests have when the program stops: a stream lasts
	// as long as the page is open, and an upload as long as the visitor likes.
	ctx, cancel := context.WithCancel(withMachine(r.Context(), endpoint, rest))
	defer cancel()
	end := func() {
		cancel()
		_ = control.SetReadDeadline(time.Now())
	}
	defer context.AfterFunc(m.stopping, end)()
	defer m.keep(r, end)()
	m.proxy.ServeHTTP(w, r.WithContext(ctx))
	return true
}

// machineVisitor is where r came from, for the log. A proxy with the viewer key is believed.
func machineVisitor(r *http.Request) string {
	if dashboard.IsViewer(r.Context()) {
		said := r.Header.Get("X-Forwarded-For")
		if ip := net.ParseIP(strings.TrimSpace(said[strings.LastIndex(said, ",")+1:])); ip != nil {
			return ip.String()
		}
	}
	return util.GetClientIP(r, false, nil)
}

// EndMachinePages ends all that is open to the hosts' pages, for a shutdown.
func (a *Application) EndMachinePages() {
	if a.machines != nil {
		a.machines.stop()
	}
}

// fromOwnPage reports whether a browser sent r for a page of this address. Browsers say so
// themselves only over HTTPS. Otherwise they name the page's address in Origin, with everything
// that is not a plain read, or in Referer.
func fromOwnPage(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin" || site == "none" && isRead(r)
	}
	page := r.Header.Get("Origin")
	if page == "" && isRead(r) {
		page = r.Header.Get("Referer")
	}
	from, err := url.Parse(page)
	return err == nil && from.Host != "" && strings.EqualFold(from.Host, r.Host)
}

func (m *machinePages) rewrite(pr *httputil.ProxyRequest) {
	endpoint, rest := machineFrom(pr.In.Context())
	target := *endpoint.URL
	target.Path, target.RawPath = strings.TrimSuffix(target.Path, "/")+"/"+rest, ""
	target.RawQuery, target.Fragment = pr.In.URL.RawQuery, ""
	pr.Out.URL, pr.Out.Host = &target, ""
	pr.Out.Header = make(http.Header)
	for _, name := range machineRequestHeaders {
		if rest == "" && strings.HasPrefix(name, "If-") {
			continue // the page is not the host's file any more
		}
		if values := pr.In.Header.Values(name); len(values) > 0 {
			pr.Out.Header[http.CanonicalHeaderKey(name)] = values
		}
	}
	for name, value := range endpoint.Headers {
		pr.Out.Header.Set(name, value)
	}
	if endpoint.AuthHeaderName != "" {
		pr.Out.Header.Set(endpoint.AuthHeaderName, endpoint.AuthHeaderValue)
	}
}

var (
	errMachineRefuses = errors.New("the host refuses the key that this gateway has for it")
	errMachineNoKey   = errors.New("the host wants a key, and its endpoint has no auth in this gateway's config. A key in a client's keychain is for that client, not for this page")
	errMachineMoved   = errors.New("the host answered with a redirect, which is not followed")
	errMachinePage    = errors.New("the host's answer cannot be used")
)

func (m *machinePages) modify(resp *http.Response) error {
	endpoint, rest := machineFrom(resp.Request.Context())
	switch {
	// As it is it would ask the visitor for a key, which is not passed on.
	case resp.StatusCode == http.StatusUnauthorized && endpoint.AuthHeaderName == "":
		return errMachineNoKey
	case resp.StatusCode == http.StatusUnauthorized:
		return errMachineRefuses
	case resp.StatusCode == http.StatusSwitchingProtocols:
		return errMachinePage // nobody asked for that
	case resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified:
		return errMachineMoved
	}
	kept := make(http.Header)
	for _, name := range machineResponseHeaders {
		if value := resp.Header.Get(name); value != "" {
			kept.Set(name, value)
		}
	}
	kept.Set("X-Accel-Buffering", "no") // for nginx, which would hold a stream back
	resp.Header, resp.Trailer = kept, nil
	if rest != "" || !strings.HasPrefix(kept.Get("Content-Type"), "text/html") {
		return nil
	}

	kept.Del("Etag")
	kept.Del("Last-Modified")
	kept.Set("Cache-Control", "no-cache")
	// Nobody may show the page within theirs and have a visitor click there unawares.
	kept.Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
	kept.Set("X-Frame-Options", "DENY")
	if resp.Request.Method == http.MethodHead {
		kept.Del("Content-Length")
		return nil
	}
	page, err := io.ReadAll(io.LimitReader(resp.Body, maxMachinePage+1))
	_ = resp.Body.Close()
	if err != nil || len(page) > maxMachinePage {
		return errMachinePage
	}
	page = withMachineStorage(page, endpoint.Name)
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(page)), int64(len(page))
	kept.Set("Content-Length", strconv.Itoa(len(page)))
	return nil
}

// withMachineStorage puts the script for the storage before all others of the page.
func withMachineStorage(page []byte, name string) []byte {
	prefix, _ := json.Marshal("machine/" + url.PathEscape(name) + "/") // a string always can be
	script := "<script>" + strings.Replace(machineStorage, `"PREFIX"`, string(prefix), 1) + "</script>"
	at := 0
	if head := htmlHead.FindIndex(page); head != nil {
		at = head[1]
	}
	return bytes.Join([][]byte{page[:at], []byte(script), page[at:]}, nil)
}

// unreachable answers in place of a host that did not.
func (m *machinePages) unreachable(w http.ResponseWriter, r *http.Request, err error) {
	if m.stopping.Err() != nil {
		w.Header().Set("Retry-After", "5")
		writeMachineError(w, http.StatusServiceUnavailable, "the gateway is being restarted")
		return
	}
	if r.Context().Err() != nil {
		return // the visitor has left
	}
	endpoint, rest := machineFrom(r.Context())
	if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
		writeMachineError(w, http.StatusRequestEntityTooLarge, "the request is larger than "+strconv.FormatInt(tooLarge.Limit, 10)+" bytes")
		return
	}
	why := "the host cannot be reached"
	for _, known := range []error{errMachineRefuses, errMachineNoKey, errMachineMoved, errMachinePage} {
		if errors.Is(err, known) {
			why = known.Error()
		}
	}
	m.app.logger.Debug("No page from a host", "endpoint", endpoint.Name, "error", err)
	if rest != "" {
		writeMachineError(w, http.StatusBadGateway, why)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusBadGateway)
	name := html.EscapeString(endpoint.Name)
	_, _ = io.WriteString(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta name="color-scheme" content="dark light"><title>`+
		name+`</title><body style="font-family:system-ui,sans-serif;padding:2rem"><h1>`+name+`</h1><p>No page: `+why+`.</p><p><a href="">Try again</a> &middot; <a href="../">Dashboard</a></p></body></html>`)
}

// writeMachineError answers in the form in which Saguaro's page looks for what to show.
func writeMachineError(w http.ResponseWriter, status int, message string) {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"message": message, "type": "gateway_error"}})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// serveMachinePage answers a request for the page of a machine, and returns false for any other.
// pattern is that of the route for r, and a route always comes first.
func (a *Application) serveMachinePage(w http.ResponseWriter, r *http.Request, pattern string) bool {
	return pattern == "" && a.machines != nil && !domain.IsViaOlla(r.Context()) && a.machines.serve(w, r)
}

// machinePath returns where the visitor of r finds the page of endpoint, or "".
func (a *Application) machinePath(r *http.Request, endpoint *domain.Endpoint) string {
	if a.machines == nil || !a.machines.mayOpen(r) {
		return ""
	}
	return a.machines.pathOf(endpoint)
}
