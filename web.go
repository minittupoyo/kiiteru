package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"sort"
)

//go:embed web/index.html web/app.css web/app.js web/tokens.css web/base.css
var webFS embed.FS

// Static assets live under /assets/<hash>/, where <hash> covers every embedded
// file. Any change yields a new URL, so they can be cached forever (browser and
// Cloudflare) without manual purges. CSS @imports are relative, so they follow.
func (a *API) mountWeb(mux *http.ServeMux) {
	sub, _ := fs.Sub(webFS, "web")

	names, _ := fs.Glob(sub, "*")
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		b, _ := fs.ReadFile(sub, n)
		h.Write([]byte(n))
		h.Write(b)
	}
	ver := hex.EncodeToString(h.Sum(nil))[:10]

	raw, _ := fs.ReadFile(sub, "index.html")
	page := bytes.ReplaceAll(raw, []byte(`"/assets/`), []byte(`"/assets/`+ver+`/`))

	index := func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Type", "text/html; charset=utf-8")
		hd.Set("Cache-Control", "no-cache")
		hd.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' https: data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		w.Write(page)
	}
	mux.HandleFunc("GET /{$}", index)
	mux.HandleFunc("GET /u/{user}", index)
	mux.HandleFunc("GET /settings", index)
	mux.HandleFunc("GET /about", index)

	files := http.FileServerFS(sub)
	mux.HandleFunc("GET /assets/{ver}/{file}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("ver") != ver || r.PathValue("file") == "index.html" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		r.URL.Path = "/" + r.PathValue("file")
		files.ServeHTTP(w, r)
	})
}
