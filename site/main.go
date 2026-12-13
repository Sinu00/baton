// Command baton-site serves Baton's landing page: the static files in this
// folder (index.html, style.css, main.js, logo.svg, robots.txt and img/), embedded. It
// follows CraftIt's contract: listen on 127.0.0.1:$PORT and answer /healthz.
package main

import (
	"embed"
	"log"
	"net/http"
	"os"
	"strings"
)

// Only the page's own files: not main.go or go.mod.
//
//go:embed index.html style.css main.js logo.svg robots.txt img
var files embed.FS

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("baton-site on 127.0.0.1:%s", port)
	log.Fatal(http.ListenAndServe("127.0.0.1:"+port, handler()))
}

func handler() http.Handler {
	static := http.FileServerFS(files)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r) // no folder listings
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
			h.Set("Cache-Control", "no-cache") // the page itself: always fresh
		} else {
			h.Set("Cache-Control", "public, max-age=3600")
		}
		static.ServeHTTP(w, r)
	})
	return mux
}
