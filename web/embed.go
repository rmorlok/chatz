//go:build web

// Package web serves the Vite production bundle from the Chatz binary.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed dist/index.html dist/assets
var bundle embed.FS

// Handler is the fallback for unmatched routes on the API listener. Only
// client-side routes get index.html. Unknown API, auth and asset paths stay 404.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		name := r.URL.Path
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if asset, ok := strings.CutPrefix(name, "/assets/"); ok {
			if !fs.ValidPath(asset) || strings.Contains(asset, "/") || asset == "." {
				http.NotFound(w, r)
				return
			}
			file := "dist/assets/" + asset
			info, err := fs.Stat(bundle, file)
			if err != nil || !info.Mode().IsRegular() {
				http.NotFound(w, r)
				return
			}
			if asset != "licenses.md" {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			http.ServeFileFS(w, r, bundle, file)
			return
		}
		switch strings.TrimSuffix(name, "/") {
		case "", "/chat", "/archive", "/plugins":
		default:
			id, ok := strings.CutPrefix(strings.TrimSuffix(name, "/"), "/chat/")
			if !ok || id == "." || !fs.ValidPath(id) || strings.Contains(id, "/") {
				http.NotFound(w, r)
				return
			}
		}
		http.ServeFileFS(w, r, bundle, "dist/index.html")
	})
}
