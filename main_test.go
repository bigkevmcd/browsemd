package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCommandHelpAndErrors(t *testing.T) {
	cmd := newCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"browsemd [directory]", "--addr", "--no-open", "--help"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("help missing %q", want)
		}
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"too many directories", []string{"one", "two"}, "accepts at most 1 arg"},
		{"unknown flag", []string{"--unknown"}, "unknown flag"},
		{"missing address", []string{"--addr"}, "flag needs an argument"},
		{"flag after directory", []string{filepath.Join(t.TempDir(), "missing"), "--addr", "127.0.0.1:0"}, "open directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newCommand()
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func testBrowser(t *testing.T) (*browser, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeTest(t, root) })
	return newBrowser(root), dir
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func request(b *browser, method, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	b.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}

func TestDirectoryBrowsing(t *testing.T) {
	b, dir := testBrowser(t)
	for _, name := range []string{"notes", "empty"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, dir, "hello #&.MD", "# Hello")
	writeFile(t, dir, "draft.markdown", "# Draft")
	writeFile(t, dir, "private.txt", "private")
	writeFile(t, dir, ".hidden.md", "hidden")
	w := request(b, http.MethodGet, "/")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{`href="/notes/"`, `href="/hello%20%23&amp;.MD"`, "draft.markdown"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in %s", want, body)
		}
	}
	for _, unwanted := range []string{"private.txt", ".hidden.md"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("listing includes %q", unwanted)
		}
	}
	if strings.Index(body, `href="/notes/"`) > strings.Index(body, "draft.markdown") {
		t.Error("directories should precede files")
	}
	w = request(b, http.MethodGet, "/notes?x=1")
	if w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != "/notes/?x=1" {
		t.Fatalf("directory redirect = %d, %q", w.Code, w.Header().Get("Location"))
	}
	w = request(b, http.MethodGet, "/empty/")
	if !strings.Contains(w.Body.String(), "No Markdown files or subdirectories.") {
		t.Error("missing empty directory message")
	}
}

func TestMarkdownRenderingAndRefresh(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "readme.md", "# Hello\n\n~~old~~\n\n| A | B |\n| --- | --- |\n| 1 | 2 |\n\n- [x] Done\n\n```go\nfmt.Println(\"hello\")\n```\n\n[Next](next.md#next)\n\n![Picture](image.png)\n")
	w := request(b, http.MethodGet, "/readme.md")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("unexpected response: %d, %v", w.Code, w.Header())
	}
	for _, want := range []string{`<h1 id="hello">Hello</h1>`, "<del>old</del>", "<table>", `type="checkbox"`, `class="language-go"`, `href="next.md#next"`, `src="image.png"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing rendered output %q", want)
		}
	}
	writeFile(t, dir, "readme.md", "# Updated")
	w = request(b, http.MethodGet, "/readme.md")
	if !strings.Contains(w.Body.String(), ">Updated</h1>") || strings.Contains(w.Body.String(), ">Hello</h1>") {
		t.Error("request did not render the updated file")
	}
	w = request(b, http.MethodHead, "/readme.md")
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("HEAD = %d, body length %d", w.Code, w.Body.Len())
	}
}

func TestSyntaxHighlighting(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "code.md", "```python\ndef hello():\n    return \"<script>alert(1)</script>\"\n```\n\n```javascript\nconst answer = 42;\n```\n\n```unknown-language\nplain <text>\n```\n\n```mermaid\ngraph TD\nA --> B\n```\n")
	w := request(b, http.MethodGet, "/code.md")
	body := w.Body.String()
	for _, want := range []string{
		`<pre class="chroma"><code class="language-python">`,
		`<pre class="chroma"><code class="language-javascript">`,
		`<span class="k">def</span>`,
		`<span class="kr">const</span>`,
		`<pre><code class="language-unknown-language">plain &lt;text&gt;`,
		`<pre><code class="language-mermaid">graph TD`,
		`src="/.browsemd/render-mermaid.js"`,
		`@media (prefers-color-scheme: dark)`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing highlighted output %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("highlighting did not escape code")
	}
}

func TestMermaidRenderingAssets(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "diagrams.md", "```mermaid\ngraph TD\nA[\"<script>alert(1)</script>\"] --> B\n```\n\n```go\nprintln(\"hello\")\n```\n")
	w := request(b, http.MethodGet, "/diagrams.md")
	body := w.Body.String()
	for _, want := range []string{
		`<code class="language-mermaid">graph TD`,
		`&lt;script&gt;alert(1)&lt;/script&gt;`,
		`<code class="language-go">`,
		`src="/.browsemd/mermaid.min.js"`,
		`src="/.browsemd/render-mermaid.js"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("diagram source was not escaped")
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self';") {
		t.Error("local diagram scripts are not permitted")
	}
	for _, asset := range []string{"/.browsemd/mermaid.min.js", "/.browsemd/render-mermaid.js"} {
		w = request(b, http.MethodGet, asset)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/javascript; charset=utf-8" || w.Body.Len() == 0 {
			t.Errorf("%s: unexpected response %d, %v", asset, w.Code, w.Header())
		}
		w = request(b, http.MethodHead, asset)
		if w.Code != http.StatusOK || w.Body.Len() != 0 {
			t.Errorf("%s: HEAD = %d, body length %d", asset, w.Code, w.Body.Len())
		}
	}
	writeFile(t, dir, "plain.md", "```go\nprintln(\"hello\")\n```")
	if strings.Contains(request(b, http.MethodGet, "/plain.md").Body.String(), "mermaid.min.js") {
		t.Error("Mermaid scripts loaded on a page without diagrams")
	}
}

func TestMermaidThemesAreAvailable(t *testing.T) {
	for _, theme := range []string{"redux-color", "redux-dark-color"} {
		quoted := []byte(`"` + theme + `"`)
		if !bytes.Contains(renderMermaidScript, quoted) {
			t.Errorf("render-mermaid.js does not select the %s theme", theme)
		}
		if !bytes.Contains(mermaidScript, quoted) {
			t.Errorf("the bundled Mermaid does not provide the %s theme", theme)
		}
	}
}

func TestUnsafeMarkdownIsNotExecutable(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "unsafe.md", "<script>alert('bad')</script>\n\n<img src=x onerror=alert(1)>\n\n[bad](javascript:alert%281%29)\n\n![external](https://example.com/image.png)\n")
	w := request(b, http.MethodGet, "/unsafe.md")
	body := w.Body.String()
	for _, unwanted := range []string{"<script>", "onerror=", `href="javascript:`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("unsafe output %q", unwanted)
		}
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "img-src 'self';") {
		t.Error("remote images are not blocked")
	}
}

func TestFileAccessRestrictions(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, ".secret.md", "hidden")
	writeFile(t, dir, "source.go", "private")
	outside := t.TempDir()
	writeFile(t, outside, "outside.md", "outside-secret")
	writeFile(t, outside, "outside.svg", "<svg/>")
	if err := os.Symlink(filepath.Join(outside, "outside.md"), filepath.Join(dir, "escape.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "outside.svg"), filepath.Join(dir, "escape.svg")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/.secret.md", "/source.go", "/missing.md", "/../outside.md", "/%2e%2e/outside.md", "/escape.md", "/escape.svg", "/.hidden.svg", "/a%5Cb.md", "//outside.md"} {
		t.Run(target, func(t *testing.T) {
			w := request(b, http.MethodGet, target)
			if w.Code < 400 || strings.Contains(w.Body.String(), "outside-secret") {
				t.Errorf("restricted path served: %d: %s", w.Code, w.Body.String())
			}
		})
	}
	for _, target := range []string{"/escape.md", "/escape.svg"} {
		if w := request(b, http.MethodGet, target); w.Code != http.StatusNotFound {
			t.Errorf("%s status = %d, want 404", target, w.Code)
		}
	}
	writeFile(t, dir, "inside.md", "# Inside")
	if err := os.Symlink("inside.md", filepath.Join(dir, "alias.md")); err != nil {
		t.Fatal(err)
	}
	if w := request(b, http.MethodGet, "/alias.md"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), ">Inside</h1>") {
		t.Error("in-root symlink should be readable")
	}
	w := request(b, http.MethodPost, "/")
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
		t.Error("POST was not rejected")
	}
}

func TestLocalImages(t *testing.T) {
	b, dir := testBrowser(t)
	image := "\x89PNG\r\n\x1a\n"
	writeFile(t, dir, "image.png", image)
	w := request(b, http.MethodGet, "/image.png")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" || w.Body.String() != image {
		t.Fatalf("unexpected image response: %d, %v, %q", w.Code, w.Header(), w.Body.String())
	}
	w = request(b, http.MethodHead, "/image.png")
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Error("image HEAD should not return a body")
	}
}

func TestDocumentSidebar(t *testing.T) {
	b, dir := testBrowser(t)
	for _, name := range []string{"docs", "docs/nested", "docs/folder.md"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, dir, "root.md", "# Root document")
	writeFile(t, dir, "docs/current.md", "# Current document")
	writeFile(t, dir, "docs/guide #&.MD", "## Not the title\n\n```\n# Not a heading\n```\n\n# A *formatted* [guide](next.md) &amp; `code` ###\n\n# Later heading")
	writeFile(t, dir, "docs/untitled.markdown", "## No H1")
	writeFile(t, dir, "docs/setext.md", "Setext title\n============\n")
	writeFile(t, dir, "docs/empty.md", "#\n\n# Later")
	writeFile(t, dir, "docs/.hidden.md", "# Hidden")
	writeFile(t, dir, "docs/private.txt", "# Private")
	writeFile(t, dir, "docs/nested/deeper.md", "# Deeper")
	writeFile(t, dir, "docs/unsafe.md", `# <img src=x onerror=alert(1)> &lt;script&gt;`)
	outside := t.TempDir()
	writeFile(t, outside, "secret.md", "# Outside secret")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(dir, "docs/escape.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("untitled.markdown", filepath.Join(dir, "docs/alias.md")); err != nil {
		t.Fatal(err)
	}
	w := request(b, http.MethodGet, "/docs/current.md")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		`<input type="checkbox" id="sidebar-toggle" class="sidebar-toggle" aria-label="Show Markdown files" aria-controls="sidebar" checked>`,
		`<label for="sidebar-toggle"><span class="hide-sidebar">Hide Markdown files</span><span class="show-sidebar">Show Markdown files</span></label>`,
		`<aside id="sidebar" class="sidebar" aria-label="Markdown files">`,
		`href="/docs/current.md" aria-current="page">Current document`,
		`href="/docs/guide%20%23&amp;.MD">A formatted guide &amp; code`,
		`href="/docs/untitled.markdown">untitled.markdown</a>`,
		`href="/docs/setext.md">Setext title`,
		`href="/docs/empty.md">empty.md</a>`,
		`href="/docs/alias.md">alias.md</a>`,
		`href="/docs/unsafe.md">&lt;script&gt;`,
		`href="/docs/folder.md/">folder.md/</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing sidebar output %q", want)
		}
	}
	for _, unwanted := range []string{"root.md", "deeper.md", ".hidden.md", "private.txt", "escape.md", "Outside secret", `href="/docs/folder.md"`, "<img src=x"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("sidebar contains %q", unwanted)
		}
	}
	if strings.Count(body, ` aria-current="page"`) != 1 {
		t.Error("only the current document should be highlighted")
	}
	if strings.Index(body, `href="/docs/current.md"`) > strings.Index(body, `href="/docs/guide`) {
		t.Error("sidebar should be sorted by filename")
	}
	writeFile(t, dir, "docs/untitled.markdown", "# New title")
	writeFile(t, dir, "docs/new.md", "# New file")
	body = request(b, http.MethodGet, "/docs/current.md").Body.String()
	for _, want := range []string{`href="/docs/untitled.markdown">New title`, `href="/docs/new.md">New file`} {
		if !strings.Contains(body, want) {
			t.Errorf("sidebar did not refresh: missing %q", want)
		}
	}
}
func TestLocalSVGImages(t *testing.T) {
	b, dir := testBrowser(t)
	if err := os.Mkdir(filepath.Join(dir, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	svg := `<svg xmlns="http://www.w3.org/2000/svg" width="100" height="50"><rect width="100" height="50"/></svg>`
	writeFile(t, dir, "docs/diagram.SVG", svg)
	writeFile(t, dir, "docs/page.md", "![Diagram](./diagram.SVG)")
	w := request(b, http.MethodGet, "/docs/page.md")
	if !strings.Contains(w.Body.String(), `src="./diagram.SVG"`) {
		t.Fatal("relative SVG image missing from rendered Markdown")
	}
	w = request(b, http.MethodGet, "/docs/diagram.SVG")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/svg+xml" || w.Body.String() != svg {
		t.Fatalf("unexpected SVG response: %d, %v, %q", w.Code, w.Header(), w.Body.String())
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "sandbox") || strings.Contains(csp, "script-src") {
		t.Errorf("SVG response has unsafe CSP: %s", csp)
	}
	w = request(b, http.MethodHead, "/docs/diagram.SVG")
	if w.Code != http.StatusOK || w.Body.Len() != 0 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Error("SVG HEAD should return secure headers and no body")
	}
}

func TestRequestName(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"/", ".", true},
		{"", ".", true},
		{"/docs/", "docs", true},
		{"/docs/a.md", "docs/a.md", true},
		{"/.hidden", "", false},
		{"/docs/.hidden/a.md", "", false},
		{"/a\\b.md", "", false},
		{"/../a.md", "", false},
		{"//a.md", "", false},
	} {
		got, ok := requestName(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("requestName(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCaseInsensitiveOrdering(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "Zebra.md", "# Zebra")
	writeFile(t, dir, "apple.md", "# Apple")
	writeFile(t, dir, "Banana.md", "# Banana")
	for _, target := range []string{"/", "/apple.md"} {
		body := request(b, http.MethodGet, target).Body.String()
		a, bn, z := strings.Index(body, "apple.md"), strings.Index(body, "Banana.md"), strings.Index(body, "Zebra.md")
		if a < 0 || a > bn || bn > z {
			t.Errorf("%s: names not in case-insensitive order (%d, %d, %d)", target, a, bn, z)
		}
	}
}

func TestOversizedMarkdown(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "small.md", "# Small")
	writeFile(t, dir, "huge.md", "# Huge\n"+strings.Repeat("x", maxMarkdownSize))
	w := request(b, http.MethodGet, "/huge.md")
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized document status = %d", w.Code)
	}
	w = request(b, http.MethodGet, "/small.md")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="/huge.md">huge.md</a>`) {
		t.Errorf("sidebar should list oversized documents by filename: %d", w.Code)
	}
	if strings.Contains(w.Body.String(), ">Huge<") {
		t.Error("oversized document should not be parsed for a title")
	}
}

func TestSidebarTitleCache(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "a.md", "# First")
	request(b, http.MethodGet, "/a.md")
	if len(b.titles.entries) != 1 {
		t.Fatalf("cache entries = %d, want 1", len(b.titles.entries))
	}
	// Poison the cached title: an unchanged file must be served from the cache.
	info, err := os.Stat(filepath.Join(dir, "a.md"))
	if err != nil {
		t.Fatal(err)
	}
	b.titles.put("a.md", info, "Cached")
	if body := request(b, http.MethodGet, "/a.md").Body.String(); !strings.Contains(body, ">Cached<") {
		t.Error("unchanged document title was not served from the cache")
	}
	// A modified file invalidates the entry.
	writeFile(t, dir, "a.md", "# Second, longer")
	if body := request(b, http.MethodGet, "/a.md").Body.String(); !strings.Contains(body, "Second, longer") || strings.Contains(body, ">Cached<") {
		t.Error("modified document title was not refreshed")
	}
}

func TestHiddenBackslashNamesNotListed(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "a\\b.md", "# Backslash")
	writeFile(t, dir, "ok.md", "# OK")
	for _, target := range []string{"/", "/ok.md"} {
		if body := request(b, http.MethodGet, target).Body.String(); strings.Contains(body, "a\\b.md") {
			t.Errorf("%s lists a backslash name", target)
		}
	}
}

func TestLiveReloadEvents(t *testing.T) {
	b, dir := testBrowser(t)
	name := "notes #1 & 100%.md"
	writeFile(t, dir, name, "# Initial")
	server := httptest.NewServer(b)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/.browsemd/events?path="+url.QueryEscape("/"+name), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, response.Body)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("unexpected stream response: %d, %v", response.StatusCode, response.Header)
	}
	reader := bufio.NewReader(response.Body)
	initial := "event: version\ndata: " + b.fingerprint(name) + "\n\n"
	data := make([]byte, len(initial))
	if _, err := io.ReadFull(reader, data); err != nil || string(data) != initial {
		t.Fatalf("initial event = %q, error = %v", data, err)
	}
	next := make(chan string, 1)
	go func() {
		data, err := io.ReadAll(reader)
		if err != nil {
			next <- "stream error: " + err.Error()
			return
		}
		next <- string(data)
	}()
	select {
	case event := <-next:
		t.Fatalf("unchanged document produced an event: %q", event)
	case <-time.After(100 * time.Millisecond):
	}
	writeFile(t, dir, name, "# Changed document")
	select {
	case event := <-next:
		want := "event: version\ndata: " + b.fingerprint(name) + "\n\n"
		if event != want || event == initial {
			t.Errorf("change event = %q, want %q", event, want)
		}
	case <-ctx.Done():
		t.Fatal("no change notification arrived")
	}
	for _, target := range []string{"/.hidden.md", "/../escape.md", "/a\\b.md"} {
		w := request(b, http.MethodGet, "/.browsemd/events?path="+url.QueryEscape(target))
		if w.Code != http.StatusNotFound {
			t.Errorf("events for %q = %d, want 404", target, w.Code)
		}
	}
	w := request(b, http.MethodHead, "/.browsemd/events?path="+url.QueryEscape("/"+name))
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Error("events HEAD should return headers without streaming")
	}
	w = request(b, http.MethodPost, "/.browsemd/events?path=/")
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST events = %d", w.Code)
	}
}

func TestLiveReload(t *testing.T) {
	b, dir := testBrowser(t)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "doc.md", "# Doc")
	writeFile(t, dir, "sub/inner.md", "# Inner")

	for _, name := range []string{"Structured Systems Design.md", "notes #1 & 100%.md", "caf\u00e9.md", "literal%20name.md"} {
		t.Run(name, func(t *testing.T) {
			writeFile(t, dir, name, "# Document")
			page := request(b, http.MethodGet, fileURL(name, false))
			version := request(b, http.MethodGet, "/.browsemd/version?path="+url.QueryEscape("/"+name))
			if page.Code != http.StatusOK || version.Code != http.StatusOK || version.Body.String() == "gone" {
				t.Fatalf("page status %d, version status %d, token %q", page.Code, version.Code, version.Body.String())
			}
			if !strings.Contains(page.Body.String(), `content="`+version.Body.String()+`"`) {
				t.Error("embedded version does not match the decoded filename's version")
			}
		})
	}

	w := request(b, http.MethodGet, "/doc.md")
	body := w.Body.String()
	if !strings.Contains(body, `src="/.browsemd/live-reload.js"`) || !strings.Contains(body, `<meta name="browsemd-version" content="`) {
		t.Error("document page is missing live reload hooks")
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "connect-src 'self';") {
		t.Error("CSP does not allow the version request")
	}
	w = request(b, http.MethodGet, "/.browsemd/live-reload.js")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/javascript; charset=utf-8" || w.Body.Len() == 0 {
		t.Errorf("live-reload.js: %d, %v", w.Code, w.Header())
	}
	if !strings.Contains(request(b, http.MethodGet, "/").Body.String(), "live-reload.js") {
		t.Error("directory page is missing live reload script")
	}

	version := func(target string) string {
		t.Helper()
		w := request(b, http.MethodGet, "/.browsemd/version?path="+target)
		if w.Code != http.StatusOK {
			t.Fatalf("version %s = %d", target, w.Code)
		}
		return w.Body.String()
	}
	// The version embedded in the page matches the version endpoint.
	if want := version("/doc.md"); !strings.Contains(body, `content="`+want+`"`) {
		t.Error("embedded version does not match the version endpoint")
	}
	initial := version("/doc.md")
	if version("/doc.md") != initial {
		t.Fatal("version changed without any edit")
	}
	for _, step := range []struct {
		name   string
		change func()
	}{
		{"edit", func() { writeFile(t, dir, "doc.md", "# Doc edited") }},
		{"add", func() { writeFile(t, dir, "new.md", "# New") }},
		{"image", func() { writeFile(t, dir, "pic.png", "png") }},
		{"remove", func() { _ = os.Remove(filepath.Join(dir, "new.md")) }},
	} {
		before := version("/doc.md")
		step.change()
		if version("/doc.md") == before {
			t.Errorf("version did not change after %s", step.name)
		}
	}
	// Directory pages watch their entries, but not unrelated hidden files.
	before := version("/sub/")
	writeFile(t, dir, "sub/.hidden.md", "hidden")
	if version("/sub/") != before {
		t.Error("hidden files should not change the version")
	}
	writeFile(t, dir, "sub/another.md", "# Another")
	if version("/sub/") == before {
		t.Error("directory version did not change after adding a file")
	}
	// A deleted document reports a distinct state so the page reloads.
	if err := os.Remove(filepath.Join(dir, "doc.md")); err != nil {
		t.Fatal(err)
	}
	if got := version("/doc.md"); got != "gone" {
		t.Errorf("deleted document version = %q", got)
	}
	for _, target := range []string{"/.secret.md", "/../x.md", "/a%5Cb.md"} {
		if w := request(b, http.MethodGet, "/.browsemd/version?path="+target); w.Code != http.StatusNotFound {
			t.Errorf("version %s = %d, want 404", target, w.Code)
		}
	}
	if w := request(b, http.MethodPost, "/.browsemd/version?path=/"); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST version = %d", w.Code)
	}
}

func TestAddrDefaultsToLoopbackEphemeralPort(t *testing.T) {
	flag := newCommand().Flags().Lookup("addr")
	if flag == nil {
		t.Fatal("no --addr flag")
	}
	if flag.DefValue != "127.0.0.1:0" {
		t.Errorf("--addr default = %q, want %q", flag.DefValue, "127.0.0.1:0")
	}
}

func TestVersionFlag(t *testing.T) {
	cmd := newCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"--version"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if want := "browsemd version " + version; !strings.Contains(output.String(), want) {
		t.Errorf("output %q missing %q", output.String(), want)
	}
}

func TestEmbeddedScriptsAreCacheable(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "a.md", "# A")
	for _, asset := range []string{"/.browsemd/mermaid.min.js", "/.browsemd/render-mermaid.js", "/.browsemd/live-reload.js"} {
		w := request(b, http.MethodGet, asset)
		etag := w.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("%s: no ETag", asset)
		}
		if cc := w.Header().Get("Cache-Control"); cc == "" || strings.Contains(cc, "no-store") {
			t.Errorf("%s: Cache-Control = %q, want a cacheable policy", asset, cc)
		}
		req := httptest.NewRequest(http.MethodGet, asset, nil)
		req.Header.Set("If-None-Match", etag)
		w = httptest.NewRecorder()
		b.ServeHTTP(w, req)
		if w.Code != http.StatusNotModified || w.Body.Len() != 0 {
			t.Errorf("%s: conditional GET = %d with %d bytes, want 304 and no body", asset, w.Code, w.Body.Len())
		}
	}
	if cc := request(b, http.MethodGet, "/a.md").Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("page Cache-Control = %q, want no-store", cc)
	}
}

func TestSidebarStateIsRemembered(t *testing.T) {
	b, dir := testBrowser(t)
	writeFile(t, dir, "a.md", "# A")
	body := request(b, http.MethodGet, "/a.md").Body.String()
	if !strings.Contains(body, `<script defer src="/.browsemd/sidebar.js"></script>`) {
		t.Error("document page does not load sidebar.js")
	}
	if dirBody := request(b, http.MethodGet, "/").Body.String(); strings.Contains(dirBody, "sidebar.js") {
		t.Error("directory page should not load sidebar.js")
	}
	w := request(b, http.MethodGet, "/.browsemd/sidebar.js")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "localStorage") {
		t.Errorf("sidebar.js: %d, %q", w.Code, w.Body.String())
	}
}

func TestSidebarLinksToSubdirectories(t *testing.T) {
	b, dir := testBrowser(t)
	for _, d := range []string{"docs/zeta", "docs/alpha", "docs/.secret", "other", "plain"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0750); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, dir, "docs/current.md", "# Current")
	writeFile(t, dir, "docs/zeta/a.md", "# Z")
	writeFile(t, dir, "docs/alpha/a.md", "# A")
	writeFile(t, dir, "docs/.secret/a.md", "# S")
	writeFile(t, dir, "other/a.md", "# O")
	body := request(b, http.MethodGet, "/docs/current.md").Body.String()
	alpha := strings.Index(body, `href="/docs/alpha/">alpha/</a>`)
	zeta := strings.Index(body, `href="/docs/zeta/">zeta/</a>`)
	if alpha < 0 || zeta < alpha {
		t.Errorf("subdirectory links missing or unsorted: alpha=%d zeta=%d", alpha, zeta)
	}
	if alpha < strings.Index(body, `href="/docs/current.md"`) {
		t.Error("subdirectories should come after the files")
	}
	jump := strings.Index(body, `<a class="jump" href="#subdirectories">`)
	if jump < 0 || jump > strings.Index(body, `href="/docs/current.md"`) {
		t.Error("missing jump link at the top of the sidebar")
	}
	if !strings.Contains(body, `<h2 id="subdirectories">Subdirectories</h2>`) {
		t.Error("missing subdirectories heading")
	}
	if strings.Contains(body, ".secret") || strings.Contains(body, `href="/other/"`) {
		t.Error("sidebar links to a hidden or unrelated directory")
	}
	writeFile(t, dir, "plain/b.md", "# B")
	if strings.Contains(request(b, http.MethodGet, "/plain/b.md").Body.String(), "ubdirectories") {
		t.Error("no heading or jump link expected without subdirectories")
	}
}
