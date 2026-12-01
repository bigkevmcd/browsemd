package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html"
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
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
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
	Sidebar []documentLink
}

type documentLink struct {
	Title   string
	Name    string
	URL     string
	Current bool
}

func (b *browser) documentLinks(current string) ([]documentLink, error) {
	dir := path.Dir(current)
	file, err := b.root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	items, err := file.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	var links []documentLink
	for _, item := range items {
		if item.IsDir() || strings.HasPrefix(item.Name(), ".") || strings.Contains(item.Name(), "\\") || !isMarkdown(item.Name()) {
			continue
		}
		name := path.Join(dir, item.Name())
		source, err := b.readMarkdown(name)
		if err != nil {
			log.Printf("read sidebar document %q: %v", name, err)
			continue
		}
		title := item.Name()
		document := b.markdown.Parser().Parse(text.NewReader(source))
		_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
			if heading, ok := node.(*ast.Heading); entering && ok && heading.Level == 1 {
				if value := strings.Join(strings.Fields(headingText(heading, source)), " "); value != "" {
					title = value
				}
				return ast.WalkStop, nil
			}
			return ast.WalkContinue, nil
		})
		links = append(links, documentLink{Title: title, Name: item.Name(), URL: fileURL(name, false), Current: name == current})
	}
	return links, nil
}

func (b *browser) readMarkdown(name string) ([]byte, error) {
	file, err := b.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	return io.ReadAll(file)
}

func headingText(node ast.Node, source []byte) string {
	var value strings.Builder
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		switch n := child.(type) {
		case *ast.Text:
			value.WriteString(html.UnescapeString(string(util.UnescapePunctuations(n.Value(source)))))
			if n.SoftLineBreak() || n.HardLineBreak() {
				value.WriteByte(' ')
			}
		case *ast.String:
			value.Write(n.Value)
		case *ast.CodeSpan:
			value.Write(n.Text(source))
		case *ast.AutoLink:
			value.Write(n.Label(source))
		default:
			value.WriteString(headingText(child, source))
		}
	}
	return value.String()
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
	for component := range strings.SplitSeq(name, "/") {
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
		p.Sidebar, err = b.documentLinks(name)
		if err != nil {
			log.Printf("read sidebar for %q: %v", name, err)
			http.Error(w, "Unable to read document list", http.StatusInternalServerError)
			return
		}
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
body { max-width: 1280px; margin: 0 auto; padding: 24px; overflow-wrap: anywhere; }
nav { display: flex; gap: 20px; padding-bottom: 16px; border-bottom: 1px solid #8885; }
.page-view { display: grid; grid-template-columns: 260px minmax(0, 1fr); gap: 32px; padding-top: 24px; }
.sidebar { position: sticky; top: 24px; align-self: start; max-height: calc(100vh - 48px); overflow-y: auto; border-right: 1px solid #8885; padding-right: 16px; }
.sidebar h2 { font-size: 1rem; margin-top: 0; }
.sidebar ul { list-style: none; margin: 0; padding: 0; }
.sidebar a { display: block; padding: 8px; border-radius: 6px; text-decoration: none; }
.sidebar a:hover { background: #8882; }
.sidebar a[aria-current="page"] { background: #8883; font-weight: bold; }
.sidebar small { display: block; font-weight: normal; opacity: .75; }
.page-view main { min-width: 0; }
@media (max-width: 720px) {
  .page-view { grid-template-columns: minmax(0, 1fr); gap: 24px; }
  .sidebar { position: static; max-height: 240px; border-right: 0; border-bottom: 1px solid #8885; padding: 0 0 16px; }
}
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
{{else}}<div class="page-view">
<aside class="sidebar" aria-label="Markdown files">
<h2>Markdown files</h2>
<ul>
{{range .Sidebar}}<li><a href="{{.URL}}"{{if .Current}} aria-current="page"{{end}}>{{.Title}}{{if ne .Title .Name}}<small>{{.Name}}</small>{{end}}</a></li>
{{else}}<li>No Markdown files.</li>{{end}}
</ul>
</aside>
<main>{{.Content}}</main>
</div>{{end}}
{{if .Mermaid}}<script defer src="/.browsemd/mermaid.min.js"></script>
<script defer src="/.browsemd/render-mermaid.js"></script>{{end}}
</body>
</html>`))
