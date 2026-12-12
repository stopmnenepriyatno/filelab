// Package web embeds the single-page browser UI (plain HTML/CSS/JS, no
// frontend framework, no build step) and serves it through http.FileServer
// over an embedded FS: the deployed binary carries its own UI, and the
// page talks to the JSON API only.
package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed index.html style.css app.js
var assets embed.FS

// Handler serves index.html (at /), style.css and app.js. Unknown paths
// 404 without a directory listing; fs.FS forbids traversal by construction.
//
// Cache validation is forced: the assets live inside the binary, so a
// re-deploy must show up without the user pressing reload twice.
func Handler() http.Handler {
	sub, err := fs.Sub(assets, ".")
	if err != nil { // embed paths are compile-time constants
		panic("web: embedded assets missing: " + err.Error())
	}
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}
