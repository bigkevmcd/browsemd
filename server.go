package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

//go:embed assets/mermaid.min.js
var mermaidScript []byte

//go:embed assets/render-mermaid.js
var renderMermaidScript []byte

//go:embed assets/live-reload.js
var liveReloadScript []byte

//go:embed assets/sidebar.js
var sidebarScript []byte

type embeddedScript struct {
	data []byte
	etag string
}

// embeddedScripts maps URL paths to the bundled scripts. They only change with
// the binary, so each carries an ETag and browsers revalidate instead of
// re-downloading them. The hashes are computed on first use.
var embeddedScripts = sync.OnceValue(func() map[string]embeddedScript {
	scripts := make(map[string]embeddedScript)
	for name, data := range map[string][]byte{
		"/.browsemd/mermaid.min.js":    mermaidScript,
		"/.browsemd/render-mermaid.js": renderMermaidScript,
		"/.browsemd/live-reload.js":    liveReloadScript,
		"/.browsemd/sidebar.js":        sidebarScript,
	} {
		sum := sha256.Sum256(data)
		scripts[name] = embeddedScript{data: data, etag: `"` + hex.EncodeToString(sum[:]) + `"`}
	}
	return scripts
})

func (b *browser) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'unsafe-inline'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/.browsemd/version":
		b.serveVersion(w, r)
		return
	case "/.browsemd/events":
		b.serveEvents(w, r)
		return
	}
	if script, ok := embeddedScripts()[r.URL.Path]; ok {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", script.etag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(script.data))
		return
	}
	name, ok := requestName(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// Stat before opening: opening a FIFO would block indefinitely.
	info, err := b.root.Stat(name)
	if err != nil {
		b.fileError(w, r, err)
		return
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	file, err := b.root.Open(name)
	if err != nil {
		b.fileError(w, r, err)
		return
	}
	defer closeLogged(file, name)
	switch {
	case info.IsDir():
		b.serveDirectory(w, r, name, file)
	case isMarkdown(name):
		b.serveMarkdown(w, r, name, file)
	case imageType(name) != "":
		serveImage(w, r, imageType(name), info, file)
	default:
		http.NotFound(w, r)
	}
}

func (b *browser) serveDirectory(w http.ResponseWriter, r *http.Request, name string, dir fs.ReadDirFile) {
	if !strings.HasSuffix(r.URL.Path, "/") {
		redirect := *r.URL
		redirect.Path += "/"
		http.Redirect(w, r, redirect.String(), http.StatusMovedPermanently)
		return
	}
	version := b.fingerprint(name)
	items, err := dir.ReadDir(-1)
	if err != nil {
		b.fileError(w, r, err)
		return
	}
	p := b.directoryPage(name, items)
	p.Version = version
	writePage(w, r, p)
}

func (b *browser) serveMarkdown(w http.ResponseWriter, r *http.Request, name string, file io.Reader) {
	version := b.fingerprint(name)
	source, err := readLimited(file)
	if errors.Is(err, errTooLarge) {
		http.Error(w, "Markdown file is too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		b.fileError(w, r, err)
		return
	}
	p, err := b.markdownPage(name, source)
	if errors.Is(err, errSidebar) {
		log.Printf("read sidebar for %q: %v", name, err)
		http.Error(w, "Unable to read document list", http.StatusInternalServerError)
		return
	}
	if err != nil {
		log.Printf("render %q: %v", name, err)
		http.Error(w, "Unable to render Markdown", http.StatusInternalServerError)
		return
	}
	p.Version = version
	writePage(w, r, p)
}

// fingerprint summarises the state of everything a page for name depends on:
// the file itself and the Markdown files, images and subdirectories beside it.
// It changes whenever any of them is added, removed or modified. It returns
// "gone" if name no longer exists.
func (b *browser) fingerprint(name string) string {
	info, err := b.root.Stat(name)
	if err != nil {
		return "gone"
	}
	dir := name
	if !info.IsDir() {
		dir = path.Dir(name)
	}
	h := sha256.New()
	if !info.IsDir() {
		// A directory's own mtime also changes for hidden entries, so only
		// files contribute their own metadata.
		_, _ = fmt.Fprintf(h, "%s|%d|%d\n", name, info.Size(), info.ModTime().UnixNano())
	}
	d, err := b.root.Open(dir)
	if err != nil {
		return "gone"
	}
	defer closeLogged(d, dir)
	items, err := d.ReadDir(-1)
	if err != nil {
		return "gone"
	}
	slices.SortFunc(items, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, item := range items {
		n := item.Name()
		if isHiddenName(n) || (!item.IsDir() && !isMarkdown(n) && imageType(n) == "") {
			continue
		}
		fi, err := b.root.Stat(path.Join(dir, n))
		if err != nil {
			_, _ = fmt.Fprintf(h, "%s|error\n", n)
			continue
		}
		_, _ = fmt.Fprintf(h, "%s|%t|%d|%d\n", n, fi.IsDir(), fi.Size(), fi.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))
}

// serveVersion reports the fingerprint of the page identified by the "path"
// query parameter so that open pages can detect changes and reload.
func (b *browser) serveVersion(w http.ResponseWriter, r *http.Request) {
	name, ok := requestName(r.URL.Query().Get("path"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, b.fingerprint(name))
	}
}

func (b *browser) serveEvents(w http.ResponseWriter, r *http.Request) {
	name, ok := requestName(r.URL.Query().Get("path"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		http.Error(w, "Streaming is unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		return
	}
	controller := http.NewResponseController(w)
	send := func(message string) bool {
		if _, err := io.WriteString(w, message); err != nil {
			log.Printf("write events for %q: %v", name, err)
			return false
		}
		if err := controller.Flush(); err != nil {
			log.Printf("flush events for %q: %v", name, err)
			return false
		}
		return true
	}
	current := b.fingerprint(name)
	if !send("event: version\ndata: " + current + "\n\n") {
		return
	}
	changes := time.NewTicker(time.Second)
	defer changes.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-changes.C:
			if next := b.fingerprint(name); next != current {
				send("event: version\ndata: " + next + "\n\n")
				return
			}
		case <-heartbeat.C:
			if !send(": keep-alive\n\n") {
				return
			}
		}
	}
}

func serveImage(w http.ResponseWriter, r *http.Request, contentType string, info fs.FileInfo, file io.ReadSeeker) {
	w.Header().Set("Content-Type", contentType)
	if contentType == "image/svg+xml" {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox; base-uri 'none'; frame-ancestors 'none'")
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

func (b *browser) fileError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist), isEscapeError(err):
		http.NotFound(w, r)
	case errors.Is(err, fs.ErrPermission):
		log.Printf("permission denied for %q: %v", r.URL.Path, err)
		http.NotFound(w, r)
	default:
		log.Printf("read %q: %v", r.URL.Path, err)
		http.Error(w, "Unable to read file", http.StatusInternalServerError)
	}
}

func parentURL(name string) string {
	return fileURL(path.Dir(name), true)
}

func fileURL(name string, dir bool) string {
	p := "/" + name
	if name == "." {
		p = "/"
	} else if dir {
		p += "/"
	}
	return (&url.URL{Path: p}).String()
}
