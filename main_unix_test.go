//go:build unix

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// requestWithTimeout fails the test, instead of hanging it, if the handler blocks.
func requestWithTimeout(t *testing.T, b *browser, target string) *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- request(b, http.MethodGet, target) }()
	select {
	case w := <-done:
		return w
	case <-time.After(3 * time.Second):
		t.Fatalf("request for %s blocked", target)
		return nil
	}
}

func TestNonRegularFilesDoNotBlock(t *testing.T) {
	b, dir := testBrowser(t)
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.md"), 0600); err != nil {
		t.Skipf("cannot create FIFO: %v", err)
	}
	writeFile(t, dir, "ok.md", "# OK")
	if w := requestWithTimeout(t, b, "/pipe.md"); w.Code != http.StatusNotFound {
		t.Errorf("FIFO status = %d, want 404", w.Code)
	}
	w := requestWithTimeout(t, b, "/ok.md")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "pipe.md") {
		t.Errorf("sidebar with FIFO: %d, lists pipe.md = %v", w.Code, strings.Contains(w.Body.String(), "pipe.md"))
	}
	if _, err := b.titleFor("pipe.md", "pipe.md"); err == nil {
		t.Error("titleFor should reject a FIFO")
	}
}

func TestSymlinkLoop(t *testing.T) {
	b, dir := testBrowser(t)
	if err := os.Symlink("loop.md", filepath.Join(dir, "loop.md")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "ok.md", "# OK")
	if w := request(b, http.MethodGet, "/loop.md"); w.Code != http.StatusInternalServerError {
		t.Errorf("loop status = %d, want 500", w.Code)
	}
	w := request(b, http.MethodGet, "/ok.md")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "loop.md") {
		t.Error("sidebar should skip an unreadable symlink")
	}
}

func TestUnreadablePaths(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks do not apply to root")
	}
	b, dir := testBrowser(t)
	writeFile(t, dir, "secret.md", "# Secret")
	writeFile(t, dir, "ok.md", "# OK")
	if err := os.Mkdir(filepath.Join(dir, "locked"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"secret.md", "locked"} {
		if err := os.Chmod(filepath.Join(dir, name), 0); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Chmod(filepath.Join(dir, name), 0700); err != nil {
				t.Errorf("restore permissions: %v", err)
			}
		}()
	}
	for _, target := range []string{"/secret.md", "/locked/"} {
		if w := request(b, http.MethodGet, target); w.Code != http.StatusNotFound {
			t.Errorf("%s status = %d, want 404", target, w.Code)
		}
	}
	if w := request(b, http.MethodGet, "/ok.md"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "secret.md") {
		t.Errorf("sidebar leaked an unreadable document: %d", w.Code)
	}
	if got := b.fingerprint("locked"); got != "gone" {
		t.Errorf("fingerprint of unreadable directory = %q", got)
	}
}

func TestExportSkipsAndDoesNotLinkFIFOs(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.md", "# A")
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, root)
	out := filepath.Join(t.TempDir(), "site")
	if err := exportSite(root, out, exportOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"index.html", "a.html"} {
		if page := readOut(t, out, name); strings.Contains(page, "pipe.html") {
			t.Errorf("%s links to FIFO", name)
		}
	}
}

func TestSidebarCacheHitDoesNotOpenFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions are not enforced for root")
	}
	b, dir := testBrowser(t)
	writeFile(t, dir, "a.md", "# A")
	writeFile(t, dir, "b.md", "# Bee")
	request(b, http.MethodGet, "/a.md")
	// An unreadable file can only keep its title if the cache is consulted
	// before the file is opened.
	if err := os.Chmod(filepath.Join(dir, "b.md"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "b.md"), 0o644) })
	if body := request(b, http.MethodGet, "/a.md").Body.String(); !strings.Contains(body, "Bee") {
		t.Error("cached sidebar title was lost because the file was opened")
	}
}
