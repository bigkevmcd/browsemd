package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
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
	"os/exec"
	"os/signal"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/spf13/cobra"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

func main() {
	cobra.CheckErr(newCommand().ExecuteContext(context.Background()))
}

func newCommand() *cobra.Command {
	return newCommandWithOpener(openBrowser)
}

func newCommandWithOpener(opener func(string) error) *cobra.Command {
	var addr, export string
	var clean, noOpen bool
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
			if clean && !cmd.Flags().Changed("export") {
				return errors.New("--clean requires --export")
			}
			if cmd.Flags().Changed("export") {
				if export == "" {
					return errors.New("output directory must not be empty")
				}
				return runExport(dir, export, exportOptions{Clean: clean})
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			open := opener
			if noOpen {
				open = nil
			}
			return run(ctx, dir, addr, open)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8080", "HTTP listen address")
	cmd.Flags().StringVar(&export, "export", "", "write a static HTML site to this directory instead of serving")
	cmd.Flags().BoolVar(&clean, "clean", false, "with --export, first remove the previous export from the output directory")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "Do not open the browser automatically")
	var output string
	exportCmd := &cobra.Command{
		Use:   "export [directory]",
		Short: "Export a static HTML site",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			if output == "" {
				return errors.New("output directory must not be empty")
			}
			return runExport(dir, output, exportOptions{Clean: clean})
		},
	}
	exportCmd.Flags().StringVar(&output, "output", "", "output directory for the static HTML site")
	exportCmd.Flags().BoolVar(&clean, "clean", false, "remove the previous export from the output directory first")
	cobra.CheckErr(exportCmd.MarkFlagRequired("output"))
	cmd.AddCommand(exportCmd)
	return cmd
}

// shutdownTimeout bounds how long in-flight requests may delay shutdown.
var shutdownTimeout = 5 * time.Second

// run serves dir on addr until ctx is cancelled.
func run(ctx context.Context, dir, addr string, opener func(string) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer closeLogged(root, "root directory")
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if opener != nil && ctx.Err() == nil {
		url := listenerURL(listener.Addr())
		go func() {
			if err := opener(url); err != nil {
				log.Printf("Could not open browser: %v", err)
			}
		}()
	}
	return serve(ctx, root, listener)
}

func listenerURL(addr net.Addr) string {
	tcpAddr := addr.(*net.TCPAddr)
	host := tcpAddr.IP.String()
	if tcpAddr.IP.IsUnspecified() {
		if tcpAddr.IP.To4() != nil {
			host = "127.0.0.1"
		} else {
			host = "::1"
		}
	} else if tcpAddr.Zone != "" {
		host += "%" + tcpAddr.Zone
	}
	return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, fmt.Sprint(tcpAddr.Port))}).String()
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "linux", "freebsd", "openbsd", "netbsd":
		cmd = exec.Command("xdg-open", url)
	default:
		return fmt.Errorf("automatic browser opening is not supported on %s", runtime.GOOS)
	}
	return cmd.Run()
}

func closeLogged(c io.Closer, name string) {
	if err := c.Close(); err != nil {
		log.Printf("close %s: %v", name, err)
	}
}

// serve serves root on listener until ctx is cancelled, then shuts down
// gracefully, forcing connections closed after shutdownTimeout.
func serve(ctx context.Context, root *os.Root, listener net.Listener) error {
	server := &http.Server{
		Handler:           newBrowser(root),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	log.Printf("Browsing %s at %s", root.Name(), listenerURL(listener.Addr()))
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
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
	titles   titleCache
	static   bool
}

func newBrowser(root *os.Root) *browser {
	return &browser{root: root, markdown: newMarkdown(false, nil)}
}

// newMarkdown builds the renderer. When static, relative links to Markdown
// files and directories are rewritten to point at the exported .html files.
func newMarkdown(static bool, isDir func(string) bool) goldmark.Markdown {
	parserOptions := []parser.Option{parser.WithAutoHeadingID()}
	if static {
		parserOptions = append(parserOptions, parser.WithASTTransformers(util.Prioritized(linkRewriter{isDir: isDir}, 100)))
	}
	return goldmark.New(
		goldmark.WithExtensions(extension.GFM, highlighting.NewHighlighting(
			highlighting.WithFormatOptions(chromahtml.WithClasses(true), chromahtml.PreventSurroundingPre(true)),
			highlighting.WithWrapperRenderer(codeBlockWrapper),
		)),
		goldmark.WithParserOptions(parserOptions...),
	)
}

func codeBlockWrapper(w util.BufWriter, ctx highlighting.CodeBlockContext, entering bool) {
	if !entering {
		_, _ = w.WriteString("</code></pre>\n")
		return
	}
	if ctx.Highlighted() {
		_, _ = w.WriteString(`<pre class="chroma"><code`)
	} else {
		_, _ = w.WriteString("<pre><code")
	}
	if language, ok := ctx.Language(); ok {
		_, _ = fmt.Fprintf(w, ` class="language-%s"`, html.EscapeString(string(language)))
	}
	_ = w.WriteByte('>')
}

func syntaxCSS() (template.CSS, error) {
	var css bytes.Buffer
	formatter := chromahtml.New(chromahtml.WithClasses(true))
	if err := formatter.WriteCSS(&css, styles.Get("github")); err != nil {
		return "", err
	}
	css.WriteString("@media (prefers-color-scheme: dark) {\n")
	if err := formatter.WriteCSS(&css, styles.Get("dracula")); err != nil {
		return "", err
	}
	css.WriteString("}\n")
	return template.CSS(css.String()), nil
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
	Version string
	Static  bool
	Home    string
	Assets  string
}

type documentLink struct {
	Title   string
	Name    string
	URL     string
	Current bool
}

// maxMarkdownSize bounds how much of a single Markdown file is read into memory.
const maxMarkdownSize = 10 << 20

var errTooLarge = errors.New("file too large")

var errSidebar = errors.New("read sidebar")

type cachedTitle struct {
	modTime time.Time
	size    int64
	title   string
}

// titleCache avoids re-reading and re-parsing unchanged documents when
// building the sidebar. Entries are keyed by path and validated against the
// file's modification time and size, so edits are picked up immediately.
type titleCache struct {
	mu      sync.Mutex
	entries map[string]cachedTitle
}

func (c *titleCache) get(name string, info fs.FileInfo) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[name]
	if !ok || e.size != info.Size() || !e.modTime.Equal(info.ModTime()) {
		return "", false
	}
	return e.title, true
}

func (c *titleCache) put(name string, info fs.FileInfo, title string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]cachedTitle)
	}
	c.entries[name] = cachedTitle{modTime: info.ModTime(), size: info.Size(), title: title}
}

// compareNames orders names case-insensitively, falling back to a byte
// comparison so the order is deterministic.
func compareNames(a, b string) int {
	if c := strings.Compare(strings.ToLower(a), strings.ToLower(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// compareEntries orders directories before files, then by name.
func compareEntries(a, b entry) int {
	if a.Dir != b.Dir {
		if a.Dir {
			return -1
		}
		return 1
	}
	return compareNames(a.Name, b.Name)
}

// isHiddenName reports whether a single directory entry name must not be
// listed or served.
func isHiddenName(name string) bool {
	return strings.HasPrefix(name, ".") || strings.Contains(name, "\\")
}

// requestName converts a URL path into a cleaned root-relative name. It
// reports false for paths that are invalid or refer to hidden entries.
func requestName(urlPath string) (string, bool) {
	name := strings.TrimSuffix(strings.TrimPrefix(urlPath, "/"), "/")
	if name == "" {
		return ".", true
	}
	if !fs.ValidPath(name) {
		return "", false
	}
	for component := range strings.SplitSeq(name, "/") {
		if component != "." && isHiddenName(component) {
			return "", false
		}
	}
	return name, true
}

// readLimited reads all of r, failing with errTooLarge past maxMarkdownSize.
func readLimited(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxMarkdownSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMarkdownSize {
		return nil, errTooLarge
	}
	return data, nil
}

// documentTitle returns the first level-one heading of source, or fallback.
func (b *browser) documentTitle(source []byte, fallback string) string {
	title := fallback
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
	return title
}

func (b *browser) documentLinks(current string) ([]documentLink, error) {
	dir := path.Dir(current)
	file, err := b.root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer closeLogged(file, dir)
	items, err := file.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b fs.DirEntry) int { return compareNames(a.Name(), b.Name()) })
	var links []documentLink
	for _, item := range items {
		if item.IsDir() || isHiddenName(item.Name()) || !isMarkdown(item.Name()) {
			continue
		}
		name := path.Join(dir, item.Name())
		if b.static && !b.exportable(name) {
			continue
		}
		title, err := b.titleFor(name, item.Name())
		if isEscapeError(err) {
			continue
		}
		if err != nil {
			log.Printf("read sidebar document %q: %v", name, err)
			continue
		}
		links = append(links, documentLink{Title: title, Name: item.Name(), URL: b.documentURL(item.Name(), name), Current: name == current})
	}
	return links, nil
}

// titleFor returns the sidebar title for the document name. Oversized
// documents are still listed, using their filename.
func (b *browser) titleFor(name, fallback string) (string, error) {
	// Stat before opening: opening a FIFO would block indefinitely.
	info, err := b.root.Stat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", name)
	}
	file, err := b.root.Open(name)
	if err != nil {
		return "", err
	}
	defer closeLogged(file, name)
	if title, ok := b.titles.get(name, info); ok {
		return title, nil
	}
	source, err := readLimited(file)
	if errors.Is(err, errTooLarge) {
		return fallback, nil
	}
	if err != nil {
		return "", err
	}
	title := b.documentTitle(source, fallback)
	b.titles.put(name, info, title)
	return title, nil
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
			for textNode := n.FirstChild(); textNode != nil; textNode = textNode.NextSibling() {
				if text, ok := textNode.(*ast.Text); ok {
					value.Write(text.Value(source))
					if text.SoftLineBreak() {
						value.WriteByte('\n')
					}
				}
			}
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

//go:embed assets/live-reload.js
var liveReloadScript []byte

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
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'unsafe-inline'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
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
	case "/.browsemd/live-reload.js":
		script = liveReloadScript
	case "/.browsemd/version":
		b.serveVersion(w, r)
		return
	case "/.browsemd/events":
		b.serveEvents(w, r)
		return
	}
	if script != nil {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(script))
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

func (b *browser) directoryPage(name string, items []fs.DirEntry) page {
	p := page{Title: name, Parent: parentURL(name), IsDir: true, Home: "/", Assets: "/.browsemd/"}
	if b.static {
		p = page{Title: name, Parent: "../index.html", IsDir: true, Static: true, Home: relativeRoot(name, true) + "index.html", Assets: relativeRoot(name, true) + staticAssetsDir + "/"}
		if name == "." {
			p.Parent = "index.html"
		}
	}
	for _, item := range items {
		if isHiddenName(item.Name()) {
			continue
		}
		if b.static && isMarkdown(item.Name()) && !b.exportable(path.Join(name, item.Name())) {
			continue
		}
		if item.IsDir() || isMarkdown(item.Name()) {
			u := fileURL(path.Join(name, item.Name()), item.IsDir())
			if b.static {
				u = staticURL(item.Name(), item.IsDir())
			}
			p.Entries = append(p.Entries, entry{Name: item.Name(), URL: u, Dir: item.IsDir()})
		}
	}
	slices.SortFunc(p.Entries, compareEntries)
	return p
}

// exportable reports whether the Markdown file name can be exported: a
// regular file within the size limit that stays inside the root.
func (b *browser) exportable(name string) bool {
	info, err := b.root.Stat(name)
	return err == nil && info.Mode().IsRegular() && info.Size() <= maxMarkdownSize
}

// documentURL is the sidebar link from the document current to sibling file.
func (b *browser) documentURL(file, current string) string {
	if b.static {
		return staticURL(file, false)
	}
	return fileURL(current, false)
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

func (b *browser) markdownPage(name string, source []byte) (page, error) {
	var rendered bytes.Buffer
	ctx := parser.NewContext()
	ctx.Set(docDirKey, path.Dir(name))
	if err := b.markdown.Convert(source, &rendered, parser.WithContext(ctx)); err != nil {
		return page{}, err
	}
	p := page{Title: name, Parent: parentURL(name), Home: "/", Assets: "/.browsemd/"}
	if b.static {
		p.Parent = "index.html"
		p.Static = true
		p.Home = relativeRoot(name, false) + "index.html"
		p.Assets = relativeRoot(name, false) + staticAssetsDir + "/"
	}
	// Goldmark's safe renderer omits raw HTML and dangerous link destinations.
	p.Content = template.HTML(rendered.String())
	p.Mermaid = bytes.Contains(rendered.Bytes(), []byte(`<code class="language-mermaid">`))
	var err error
	p.Sidebar, err = b.documentLinks(name)
	if err != nil {
		return page{}, fmt.Errorf("%w: %w", errSidebar, err)
	}
	return p, nil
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

func writePage(w http.ResponseWriter, r *http.Request, p page) {
	var output bytes.Buffer
	if err := pageTemplate.Execute(&output, p); err != nil {
		log.Printf("render page %q: %v", p.Title, err)
		http.Error(w, "Unable to render page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method != http.MethodHead {
		if _, err := w.Write(output.Bytes()); err != nil {
			log.Printf("write page %q: %v", p.Title, err)
		}
	}
}

// isEscapeError reports whether err comes from os.Root refusing a path, such
// as a symlink, that resolves outside the root. The os package has no exported
// sentinel for this, so the message is matched.
func isEscapeError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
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

//go:embed assets/page.html
var templateFS embed.FS

var pageTemplate = template.Must(template.New("page.html").Funcs(template.FuncMap{"syntaxCSS": syntaxCSS}).ParseFS(templateFS, "assets/page.html"))
