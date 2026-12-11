package main

import (
	"context"
	"errors"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/go-cmp/cmp"
)

func closeTest(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

func startServer(t *testing.T, dir string) (url string, cancel context.CancelFunc, result chan error) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeTest(t, root) })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	result = make(chan error, 1)
	go func() { result <- serve(ctx, root, listener) }()
	return "http://" + listener.Addr().String(), cancel, result
}

func waitResult(t *testing.T, result chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
		return nil
	}
}

func TestServeGracefulShutdown(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.md", "# Served")
	url, cancel, result := startServer(t, dir)
	resp, err := http.Get(url + "/a.md")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	closeTest(t, resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), ">Served</h1>") {
		t.Fatalf("unexpected response %d: %s", resp.StatusCode, body)
	}
	cancel()
	if err := waitResult(t, result); err != nil {
		t.Errorf("graceful shutdown returned %v", err)
	}
}

func TestServeShutdownWithEventStream(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "doc.md", "# Document")
	url, cancel, result := startServer(t, dir)
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Get(url + "/.browsemd/events?path=/doc.md")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, response.Body)
	cancel()
	if err := waitResult(t, result); err != nil {
		t.Errorf("shutdown with active event stream = %v", err)
	}
}

func TestServeForcedShutdown(t *testing.T) {
	old := shutdownTimeout
	shutdownTimeout = 50 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = old })
	url, cancel, result := startServer(t, t.TempDir())
	// An unfinished request keeps the connection from becoming idle.
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, conn)
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := waitResult(t, result); err == nil || !strings.Contains(err.Error(), "shutdown") {
		t.Errorf("forced shutdown error = %v", err)
	}
}

func TestServeStopsWhenListenerFails(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, root)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- serve(context.Background(), root, listener) }()
	time.Sleep(20 * time.Millisecond)
	closeTest(t, listener)
	if err := waitResult(t, result); err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Errorf("serve error = %v, want a listener error", err)
	}
}

func TestRunErrors(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, occupied)
	for name, addr := range map[string]string{"in use": occupied.Addr().String(), "invalid": "not-an-address"} {
		if err := run(context.Background(), t.TempDir(), addr, nil); err == nil || !strings.Contains(err.Error(), "listen") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run(ctx, t.TempDir(), "127.0.0.1:0", nil); err != nil {
		t.Errorf("run with cancelled context = %v", err)
	}
}

func TestListenerURL(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want string
	}{
		{"127.0.0.1:1234", "http://127.0.0.1:1234"},
		{"0.0.0.0:1234", "http://127.0.0.1:1234"},
		{"[::]:1234", "http://[::1]:1234"},
		{"[::1]:1234", "http://[::1]:1234"},
		{"[fe80::1%en0]:1234", "http://[fe80::1%25en0]:1234"},
	} {
		addr, err := net.ResolveTCPAddr("tcp", tc.addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := listenerURL(addr); got != tc.want {
			t.Errorf("listenerURL(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

func TestCommandBrowserOpening(t *testing.T) {
	for _, tc := range []struct {
		name   string
		noOpen bool
	}{
		{"default", false},
		{"disabled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := listener.Addr().String()
			closeTest(t, listener)

			opened := make(chan string, 1)
			cmd := newCommandWithOpener(func(url string) error {
				opened <- url
				return errors.New("browser unavailable")
			})
			args := []string{"--addr", addr, t.TempDir()}
			if tc.noOpen {
				args = append(args, "--no-open")
			}
			cmd.SetArgs(args)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			result := make(chan error, 1)
			go func() { result <- cmd.ExecuteContext(ctx) }()

			serverURL := "http://" + addr
			client := &http.Client{Timeout: time.Second}
			deadline := time.Now().Add(5 * time.Second)
			for {
				resp, err := client.Get(serverURL)
				if err == nil {
					closeTest(t, resp.Body)
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("server status = %d", resp.StatusCode)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("server did not start: %v", err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			select {
			case got := <-opened:
				if tc.noOpen || got != serverURL {
					t.Errorf("opened %q, no-open = %v, want %q", got, tc.noOpen, serverURL)
				}
			case <-time.After(100 * time.Millisecond):
				if !tc.noOpen {
					t.Error("browser was not opened")
				}
			}
			cancel()
			if err := waitResult(t, result); err != nil {
				t.Errorf("server failed after browser opening: %v", err)
			}
		})
	}
}

func TestRunOpensActualEphemeralPort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	opened := make(chan string, 1)
	result := make(chan error, 1)
	dir := t.TempDir()
	go func() {
		result <- run(ctx, dir, "127.0.0.1:0", func(url string) error {
			opened <- url
			return nil
		})
	}()
	select {
	case url := <-opened:
		resp, err := http.Get(url)
		if err != nil {
			t.Fatalf("opening %q: %v", url, err)
		}
		closeTest(t, resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status = %d", resp.StatusCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("browser was not opened")
	}
	cancel()
	if err := waitResult(t, result); err != nil {
		t.Fatal(err)
	}
}

func TestImageType(t *testing.T) {
	for name, want := range map[string]string{
		"a.png": "image/png", "a.JPG": "image/jpeg", "a.jpeg": "image/jpeg", "a.gif": "image/gif",
		"a.webp": "image/webp", "a.avif": "image/avif", "a.ico": "image/x-icon", "a.svg": "image/svg+xml",
		"a.txt": "", "png": "",
	} {
		if got := imageType(name); got != want {
			t.Errorf("imageType(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestCompareNamesAndEntries(t *testing.T) {
	if compareNames("a.md", "B.md") >= 0 || compareNames("B.md", "a.md") <= 0 {
		t.Error("names should compare case-insensitively")
	}
	if compareNames("A.md", "a.md") >= 0 || compareNames("a.md", "a.md") != 0 {
		t.Error("equal-folding names should fall back to byte order")
	}
	dir, file := entry{Name: "z", Dir: true}, entry{Name: "a"}
	if compareEntries(dir, file) >= 0 || compareEntries(file, dir) <= 0 {
		t.Error("directories should sort before files")
	}
	if compareEntries(entry{Name: "b"}, entry{Name: "A"}) <= 0 {
		t.Error("entries of the same kind should sort by name")
	}
}

func TestDocumentTitles(t *testing.T) {
	b, _ := testBrowser(t)
	for _, tc := range []struct{ name, source, want string }{
		{"plain", "# Title", "Title"},
		{"code span", "# Use `go test` now", "Use go test now"},
		{"code span literals", "# Use `a &amp; \\* b`", "Use a &amp; \\* b"},
		{"multiline code span", "Use `line one\nline two`\n======================", "Use line one line two"},
		{"emphasis and link", "# A *b* [c](d.md)", "A b c"},
		{"entity and escape", "# R&amp;D \\* done", "R&D * done"},
		{"soft break", "Line one\nline two\n========", "Line one line two"},
		{"hard break", "Line one  \nline two\n========", "Line one line two"},
		{"autolink", "# See <https://example.com/x>", "See https://example.com/x"},
		{"bare link", "# See https://example.com/y", "See https://example.com/y"},
		{"no h1", "## Sub", "fallback.md"},
		{"empty first h1 stops the search", "#\n\n# Later", "fallback.md"},
	} {
		if got := b.documentTitle([]byte(tc.source), "fallback.md"); got != tc.want {
			t.Errorf("%s: title = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestReadLimitedErrors(t *testing.T) {
	boom := errors.New("boom")
	if _, err := readLimited(iotest.ErrReader(boom)); !errors.Is(err, boom) {
		t.Errorf("read error = %v", err)
	}
	if _, err := readLimited(strings.NewReader(strings.Repeat("x", maxMarkdownSize+1))); !errors.Is(err, errTooLarge) {
		t.Errorf("oversized error = %v", err)
	}
	if data, err := readLimited(strings.NewReader(strings.Repeat("x", maxMarkdownSize))); err != nil || len(data) != maxMarkdownSize {
		t.Errorf("exact-limit read = %d bytes, %v", len(data), err)
	}
}

func TestFileErrorStatuses(t *testing.T) {
	b, _ := testBrowser(t)
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"missing":    {os.ErrNotExist, http.StatusNotFound},
		"permission": {os.ErrPermission, http.StatusNotFound},
		"other":      {errors.New("boom"), http.StatusInternalServerError},
	} {
		w := httptest.NewRecorder()
		b.fileError(w, httptest.NewRequest(http.MethodGet, "/x.md", nil), tc.err)
		if w.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", name, w.Code, tc.want)
		}
	}
}

func TestServeMarkdownFailures(t *testing.T) {
	b, _ := testBrowser(t)
	req := httptest.NewRequest(http.MethodGet, "/x.md", nil)
	w := httptest.NewRecorder()
	b.serveMarkdown(w, req, "x.md", iotest.ErrReader(errors.New("boom")))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("read failure status = %d", w.Code)
	}
	w = httptest.NewRecorder()
	b.serveMarkdown(w, req, "missing/x.md", strings.NewReader("# x"))
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "document list") {
		t.Errorf("sidebar failure = %d: %s", w.Code, w.Body.String())
	}
	if _, err := b.documentLinks("missing/x.md"); err == nil {
		t.Error("documentLinks should fail for a missing directory")
	}
	if _, err := b.titleFor("missing.md", "missing.md"); err == nil {
		t.Error("titleFor should fail for a missing file")
	}
}

type failingWriter struct{ header http.Header }

func (f *failingWriter) Header() http.Header        { return f.header }
func (f *failingWriter) Write([]byte) (int, error)  { return 0, errors.New("closed") }
func (f *failingWriter) WriteHeader(statusCode int) {}

func TestWritePageFailures(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	// A failed response write is logged, not fatal.
	writePage(&failingWriter{header: http.Header{}}, r, page{Title: "x"})

	old := pageTemplate
	pageTemplate = template.Must(template.New("page").Parse("{{.Missing}}"))
	t.Cleanup(func() { pageTemplate = old })
	w := httptest.NewRecorder()
	writePage(w, r, page{Title: "x"})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("template failure status = %d", w.Code)
	}
}

func TestFingerprintOfMissingPath(t *testing.T) {
	b, _ := testBrowser(t)
	if got := b.fingerprint("missing/x.md"); got != "gone" {
		t.Errorf("fingerprint = %q", got)
	}
}

func TestStartURL(t *testing.T) {
	const base = "http://127.0.0.1:1234"
	withReadme := t.TempDir()
	if err := os.WriteFile(filepath.Join(withReadme, "README.md"), []byte("# Hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	readmeDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(readmeDir, "README.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		dir  string
		want string
	}{
		"no readme":          {t.TempDir(), base},
		"readme":             {withReadme, base + "/README.md"},
		"readme is a folder": {readmeDir, base},
	} {
		t.Run(name, func(t *testing.T) {
			root, err := os.OpenRoot(tc.dir)
			if err != nil {
				t.Fatal(err)
			}
			defer closeTest(t, root)
			if diff := cmp.Diff(tc.want, startURL(root, base)); diff != "" {
				t.Errorf("startURL mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSyntaxCSSIsComputedOnce(t *testing.T) {
	first, err := syntaxCSS()
	if err != nil || first == "" {
		t.Fatalf("syntaxCSS() = %d bytes, %v", len(first), err)
	}
	if allocs := testing.AllocsPerRun(10, func() { _, _ = syntaxCSS() }); allocs != 0 {
		t.Errorf("syntaxCSS allocates %v times per call, want 0", allocs)
	}
}

func TestIsVisiblePath(t *testing.T) {
	for name, want := range map[string]bool{
		".":          true,
		"a.md":       true,
		"dir/a.md":   true,
		"./a.md":     false, // not a clean path
		"../a.md":    false,
		"/a.md":      false,
		".hidden":    false,
		"dir/.git/x": false,
		"a\\b.md":    false,
		"dir/a\\b":   false,
		"":           false,
	} {
		if got := isVisiblePath(name); got != want {
			t.Errorf("isVisiblePath(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestOpenRegular(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	b := &browser{root: root}

	f, ok, err := b.openRegular("a.md")
	if err != nil || !ok || f == nil {
		t.Fatalf("openRegular(a.md) = %v, %v, %v", f, ok, err)
	}
	_ = f.Close()
	if f, ok, err := b.openRegular("sub"); err != nil || ok || f != nil {
		t.Errorf("openRegular(sub) = %v, %v, %v, want nil, false, nil", f, ok, err)
	}
	if _, ok, err := b.openRegular("missing.md"); err == nil || ok {
		t.Errorf("openRegular(missing.md) = %v, %v, want an error", ok, err)
	}
}
