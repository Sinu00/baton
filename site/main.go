// Command baton-site serves Baton's landing page: the static files in this
// folder (index.html, style.css, main.js, logo.svg, robots.txt and img/), embedded. It
// follows CraftIt's contract: listen on 127.0.0.1:$PORT and answer /healthz.
package main

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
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

// etags holds a content hash for every embedded file, so browsers can ask
// "has this changed?" on each visit and get a quick 304 when it hasn't, instead
// of reusing a stale copy for an hour.
var etags = func() map[string]string {
	m := map[string]string{}
	fs.WalkDir(files, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		m["/"+path] = `"` + hex.EncodeToString(sum[:8]) + `"`
		return nil
	})
	m["/"] = m["/index.html"]
	return m
}()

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
		// Always check with the server; the ETag makes an unchanged file a 304.
		h.Set("Cache-Control", "no-cache")
		if tag, ok := etags[r.URL.Path]; ok {
			h.Set("ETag", tag)
		}
		static.ServeHTTP(w, r)
	})
	return mux
}
