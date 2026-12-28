// Package web serves the page and the JSON it reads.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"

	"github.com/PlatanosVerdes/bifrost/internal/access"
)

// Lit is vendored under static/vendor so the page needs nothing but this process. iOS ignores SVG
// icons on the home screen, so it gets a PNG of favicon.svg, its background squared because iOS
// rounds the corners itself.
//
//go:generate sh -c "echo 'svg > rect:first-of-type { rx: 0; ry: 0 }' | rsvg-convert --width 180 --height 180 --stylesheet /dev/stdin static/favicon.svg -o static/apple-touch-icon.png"
//go:embed static
var webFS embed.FS

var static = func() fs.FS {
	sub, err := fs.Sub(webFS, "static")
	if err != nil {
		panic(err)
	}
	return sub
}()

var webFiles = http.FileServer(http.FS(static))

// isPage is any file the page is made of; every other path is the proxy's.
func isPage(path string) bool {
	if path == "/" {
		return true
	}
	info, err := fs.Stat(static, strings.TrimPrefix(path, "/"))
	return err == nil && !info.IsDir()
}

func servePage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	webFiles.ServeHTTP(w, r)
}

// serveHome answers with the page itself whatever the path, as for a channel's link.
func serveHome(w http.ResponseWriter, r *http.Request) {
	home := r.Clone(r.Context())
	home.URL.Path = "/"
	servePage(w, home)
}

func guarded(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next(w, r)
	}
}

func Routes(a *API, acc *access.Access) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if a.Catalog.Count() == 0 {
			http.Error(w, "no channel list yet", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/api/status", guarded(a.serveStatus))
	mux.HandleFunc("/api/channels", guarded(a.serveChannels))
	mux.HandleFunc("POST /api/channels/{slug}/source", guarded(acc.Audited("picked the source", a.Hub.ServePick)))
	mux.HandleFunc("POST /api/channels/{slug}/blocked/{id}", guarded(acc.Audited("blocked a source", a.serveBlock)))
	mux.HandleFunc("DELETE /api/channels/{slug}/blocked/{id}", guarded(acc.Audited("unblocked a source", a.serveBlock)))
	mux.HandleFunc("GET /api/thumbs/{id}", guarded(a.serveThumb))
	mux.HandleFunc("POST /api/channels/{slug}/survey", guarded(acc.Audited("checked the sources", a.Hub.ServeSurvey)))
	mux.HandleFunc("/api/access", guarded(acc.Serve))
	mux.HandleFunc("/api/access/members", guarded(acc.ServeMembers))
	mux.HandleFunc("/api/access/links", guarded(acc.ServeLinks))
	mux.HandleFunc("/join/{token}", guarded(acc.ServeJoin))
	// The whole subtree, not GET /c/{link}: /c/ and /c/x/y would otherwise fall through to the proxy.
	mux.HandleFunc("/c/", func(w http.ResponseWriter, r *http.Request) {
		// Until the first list read after a start every link is unknown, so it gets the page, not a 404.
		if a.Catalog.Count() > 0 && a.Catalog.ByLink(strings.TrimPrefix(r.URL.Path, "/c/")) == "" {
			http.NotFound(w, r)
			return
		}
		guarded(serveHome)(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if isPage(r.URL.Path) {
			guarded(servePage)(w, r)
			return
		}
		// No path of one segment reaches the proxy, so nothing the tunnel lets through can open a stream.
		if !strings.Contains(strings.TrimPrefix(r.URL.Path, "/"), "/") {
			http.NotFound(w, r)
			return
		}
		a.Hub.Serve(w, r)
	})
	return mux
}
