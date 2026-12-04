package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PlatanosVerdes/bifrost/internal/access"
	"github.com/PlatanosVerdes/bifrost/internal/catalog"
	"github.com/PlatanosVerdes/bifrost/internal/stream"
)

func TestPageAndAPIHeaders(t *testing.T) {
	a := testAPI(stream.Config{Engine: "http://127.0.0.1:1"})
	mux := Routes(a, access.New(access.Config{}))
	want := map[string]string{
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "frame-ancestors 'none'",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "same-origin",
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/"}, {"GET", "/app.js"}, {"GET", "/vendor/lit-all.min.js"}, {"GET", "/favicon.svg"}, {"GET", "/apple-touch-icon.png"},
		{"GET", "/api/status"}, {"GET", "/api/channels"}, {"GET", "/api/access"}, {"POST", "/api/access/members"},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		for k, v := range want {
			if got := w.Header().Get(k); got != v {
				t.Errorf("%s %s: %s is %q, want %q", c.method, c.path, k, got, v)
			}
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/vendor/lit-all.min.js", nil))
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("a script is served as %q, which nosniff would refuse to run", ct)
	}
}

func TestPageIsServed(t *testing.T) {
	for path, want := range map[string]string{"/": "bifrost-app", "/app.js": "/api/channels", "/vendor/lit-all.min.js": "LitElement", "/favicon.svg": "<svg", "/apple-touch-icon.png": "PNG"} {
		rec := httptest.NewRecorder()
		servePage(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GET %s: %d, missing %q", path, rec.Code, want)
		}
	}
	if isPage("/channel/channel-a-1080p") || isPage("/ace/getstream") || !isPage("/") || !isPage("/favicon.svg") || !isPage("/i18n.js") || isPage("/vendor") {
		t.Error("isPage routes streams to the page or the page to the proxy")
	}
}

// testAPI builds a hub from cfg, with an empty catalog and guide unless given, and the page's API over it.
func testAPI(cfg stream.Config) *API {
	if cfg.Catalog == nil {
		cfg.Catalog = &catalog.Catalog{}
	}
	if cfg.Schedule == nil {
		cfg.Schedule = &catalog.Schedule{}
	}
	return &API{Hub: stream.NewHub(cfg), Catalog: cfg.Catalog, List: &catalog.Board{}}
}

func TestChannelLinkServesThePage(t *testing.T) {
	t.Parallel()
	cat := &catalog.Catalog{}
	cat.Set([]string{"channel-a-1080p"}, map[string]*catalog.Group{"channel-a-1080p": {Name: "Channel A 1080p", IDs: []string{"aa"}}})
	mux := Routes(testAPI(stream.Config{Engine: "http://127.0.0.1:1", Catalog: cat}), access.New(access.Config{}))
	link := "/c/" + catalog.Link("channel-a-1080p")
	for _, c := range []struct {
		path, want string
		code       int
	}{
		{link, "bifrost-app", http.StatusOK},
		{link + "?id=0123456789abcdef0123456789abcdef01234567", "bifrost-app", http.StatusOK},
		{"/c/00000000", "404 page not found", http.StatusNotFound},
		{"/c/", "404 page not found", http.StatusNotFound},
		{link + "/more", "404 page not found", http.StatusNotFound},
		{"/channel-a-1080p", "404 page not found", http.StatusNotFound},
		{"/channel-a-1080p?id=0123456789abcdef0123456789abcdef01234567", "404 page not found", http.StatusNotFound},
		{"/app.js", "/api/channels", http.StatusOK},
		{"/channel/no-such-channel", "unknown channel", http.StatusNotFound},
	} {
		t.Run(c.path, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, c.path, nil))
			if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
				t.Errorf("GET %s: %d %q, want %d with %q", c.path, w.Code, w.Body.String(), c.code, c.want)
			}
			if c.code == http.StatusOK && w.Header().Get("X-Frame-Options") != "DENY" {
				t.Errorf("GET %s is served without the page's headers", c.path)
			}
		})
	}
}

func TestChannelLinkBeforeTheFirstListRead(t *testing.T) {
	t.Parallel()
	mux := Routes(testAPI(stream.Config{Engine: "http://127.0.0.1:1"}), access.New(access.Config{}))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/c/"+catalog.Link("channel-a-1080p"), nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "bifrost-app") {
		t.Errorf("a link before the list is read: %d, want the page", w.Code)
	}
}
