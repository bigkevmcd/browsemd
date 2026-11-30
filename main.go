package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
)

func main() {
	if err := newCommand().Execute(); err != nil {
		log.Fatal(err)
	}
}

func newCommand() *cobra.Command {
	var addr string
	cmd := &cobra.Command{
		Use:           "browsemd [directory]",
		Short:         "Browse and render a directory of Markdown files",
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			return run(dir, addr)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8080", "HTTP listen address")
	return cmd
}

func run(dir, addr string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer root.Close()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	server := &http.Server{
		Handler:           newBrowser(root),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	log.Printf("Browsing %s at http://%s", root.Name(), listener.Addr())
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("shutdown: %w", err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

type browser struct {
	root     *os.Root
	markdown goldmark.Markdown
}

func newBrowser(root *os.Root) *browser {
	return &browser{
		root: root,
		markdown: goldmark.New(
			goldmark.WithExtensions(extension.GFM),
			goldmark.WithParserOptions(parser.WithAutoHeadingID()),
		),
	}
}

type entry struct {
	Name string
	URL  string
	Dir  bool
}

type page struct {
	Title   string
	Parent  string
	IsDir   bool
	Entries []entry
	Content template.HTML
	Mermaid bool
}

//go:embed assets/mermaid.min.js
var mermaidScript []byte

//go:embed assets/render-mermaid.js
var renderMermaidScript []byte

func isMarkdown(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown":
		return true
	}
	return false
}

func imageType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".avif":
		return "image/avif"
	case ".ico":
		return "image/x-icon"
	case ".svg":
		return "image/svg+xml"
	}
	return ""
}

func (b *browser) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var script []byte
	switch r.URL.Path {
	case "/.browsemd/mermaid.min.js":
		script = mermaidScript
	case "/.browsemd/render-mermaid.js":
		script = renderMermaidScript
	}
	if script != nil {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(script))
		return
	}
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if name == "" {
		name = "."
	}
	if !fs.ValidPath(name) || strings.Contains(name, "\\") {
		http.NotFound(w, r)
		return
	}
	for _, component := range strings.Split(name, "/") {
		if component != "." && strings.HasPrefix(component, ".") {
			http.NotFound(w, r)
			return
		}
	}
	file, err := b.root.Open(name)
	if err != nil {
		b.fileError(w, r, err)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		b.fileError(w, r, err)
		return
	}
	p := page{Title: name, Parent: parentURL(name)}
	if info.IsDir() {
		if !strings.HasSuffix(r.URL.Path, "/") {
			redirect := *r.URL
			redirect.Path += "/"
			http.Redirect(w, r, redirect.String(), http.StatusMovedPermanently)
			return
		}
		items, err := file.ReadDir(-1)
		if err != nil {
			b.fileError(w, r, err)
			return
		}
		p.IsDir = true
		for _, item := range items {
			if strings.HasPrefix(item.Name(), ".") {
				continue
			}
			if item.IsDir() || isMarkdown(item.Name()) {
				p.Entries = append(p.Entries, entry{Name: item.Name(), URL: fileURL(path.Join(name, item.Name()), item.IsDir()), Dir: item.IsDir()})
			}
		}
		sort.Slice(p.Entries, func(i, j int) bool {
			a, b := p.Entries[i], p.Entries[j]
			if a.Dir != b.Dir {
				return a.Dir
			}
			return a.Name < b.Name
		})
	} else if !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	} else if isMarkdown(name) {
		source, err := io.ReadAll(file)
		if err != nil {
			b.fileError(w, r, err)
			return
		}
		var rendered bytes.Buffer
		if err := b.markdown.Convert(source, &rendered); err != nil {
			log.Printf("render %q: %v", name, err)
			http.Error(w, "Unable to render Markdown", http.StatusInternalServerError)
			return
		}
		// Goldmark's safe renderer omits raw HTML and dangerous link destinations.
		p.Content = template.HTML(rendered.String())
		p.Mermaid = bytes.Contains(rendered.Bytes(), []byte(`<code class="language-mermaid">`))
	} else if contentType := imageType(name); contentType != "" {
		w.Header().Set("Content-Type", contentType)
		if contentType == "image/svg+xml" {
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox; base-uri 'none'; frame-ancestors 'none'")
		}
		http.ServeContent(w, r, info.Name(), info.ModTime(), file)
		return
	} else {
		http.NotFound(w, r)
		return
	}
	var output bytes.Buffer
	if err := pageTemplate.Execute(&output, p); err != nil {
		log.Printf("render page %q: %v", name, err)
		http.Error(w, "Unable to render page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method != http.MethodHead {
		_, err := w.Write(output.Bytes())
		if err != nil {
			log.Printf("write page %q: %v", name, err)
		}
	}
}

func (b *browser) fileError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		http.NotFound(w, r)
		return
	}
	log.Printf("read %q: %v", r.URL.Path, err)
	http.Error(w, "Unable to read file", http.StatusInternalServerError)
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

var pageTemplate = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} - browsemd</title>
<style>
:root { color-scheme: light dark; font-family: system-ui, sans-serif; line-height: 1.6; }
body { max-width: 960px; margin: 0 auto; padding: 24px; overflow-wrap: anywhere; }
nav { display: flex; gap: 20px; padding-bottom: 16px; border-bottom: 1px solid #8885; }
a { color: light-dark(#0969da, #79b8ff); }
h1, h2, h3 { line-height: 1.25; }
pre { overflow-x: auto; padding: 16px; background: #8882; border-radius: 6px; }
code { font-family: ui-monospace, monospace; background: #8882; padding: .1em .25em; }
pre code { background: none; padding: 0; }
img { max-width: 100%; height: auto; }
.mermaid-diagram { overflow-x: auto; text-align: center; }
.mermaid-diagram svg { max-width: 100%; height: auto; }
.mermaid-error { color: light-dark(#b42318, #ffb4a9); }
blockquote { margin-left: 0; padding-left: 16px; border-left: 4px solid #8886; }
table { border-collapse: collapse; display: block; overflow-x: auto; }
th, td { border: 1px solid #8886; padding: 6px 12px; }
.files { list-style: none; padding: 0; }
.files li { padding: 8px 0; border-bottom: 1px solid #8883; }
</style>
</head>
<body>
<nav aria-label="Navigation"><a href="/">browsemd</a><a href="{{.Parent}}">Parent directory</a></nav>
{{if .IsDir}}
<h1>{{.Title}}/</h1>
<ul class="files">
{{range .Entries}}<li><a href="{{.URL}}">{{.Name}}{{if .Dir}}/{{end}}</a></li>
{{else}}<li>No Markdown files or subdirectories.</li>{{end}}
</ul>
{{else}}<main>{{.Content}}</main>{{end}}
{{if .Mermaid}}<script defer src="/.browsemd/mermaid.min.js"></script>
<script defer src="/.browsemd/render-mermaid.js"></script>{{end}}
</body>
</html>`))
