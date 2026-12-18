package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testExport(t *testing.T, files map[string]string) (out string) {
	t.Helper()
	out, err := tryExport(t, files)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func tryExport(t *testing.T, files map[string]string) (out string, err error) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeTest(t, root) })
	out = filepath.Join(t.TempDir(), "site")
	return out, exportSite(root, out, exportOptions{})
}

func readOut(t *testing.T, out, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(out, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func assertContains(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestExportRendersMarkdownToHTML(t *testing.T) {
	out := testExport(t, map[string]string{"readme.md": "# Hello\n\nworld"})
	assertContains(t, readOut(t, out, "readme.html"), "<h1 id=\"hello\">Hello</h1>")
}

func TestExportHasNoLiveReload(t *testing.T) {
	out := testExport(t, map[string]string{"readme.md": "# Hello"})
	page := readOut(t, out, "readme.html")
	if strings.Contains(page, "live-reload") || strings.Contains(page, "browsemd-version") {
		t.Errorf("static page contains live reload:\n%s", page)
	}
}

func TestExportRewritesMarkdownLinks(t *testing.T) {
	out := testExport(t, map[string]string{
		"a.md": "[b](b.md) [c](sub/c.markdown#top) [ext](https://x.org/y.md) [frag](#here)",
		"b.md": "b",
	})
	assertContains(t, readOut(t, out, "a.html"),
		`href="b.html"`, `href="sub/c.html#top"`, `href="https://x.org/y.md"`, `href="#here"`)
}

func TestExportSidebarAndNavigationAreRelative(t *testing.T) {
	out := testExport(t, map[string]string{"sub/a.md": "# A", "sub/b.md": "# B"})
	page := readOut(t, out, "sub/a.html")
	assertContains(t, page, `href="b.html"`, `href="../index.html"`, `id="sidebar-toggle"`, `id="sidebar"`)
	if strings.Contains(page, `href="/`) {
		t.Errorf("page has root-absolute link:\n%s", page)
	}
}

func TestExportDoesNotOpenBrowser(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.md", "# A")
	out := filepath.Join(t.TempDir(), "site")
	opened := false
	cmd := newCommandWithOpener(func(string) error {
		opened = true
		return nil
	})
	cmd.SetArgs([]string{"export", dir, "--output", out})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if opened {
		t.Error("export opened the browser")
	}
	assertContains(t, readOut(t, out, "a.html"), "<h1")
}

func TestExportCommandRequiresOutput(t *testing.T) {
	for _, args := range [][]string{{"export"}, {"export", "--output", ""}} {
		cmd := newCommandWithOpener(nil)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "output") {
			t.Errorf("args %q: error = %v, want missing or empty output", args, err)
		}
	}
}

func TestExportCollisionKeepsExistingOutput(t *testing.T) {
	for _, names := range [][]string{{"index.md"}, {"a.md", "a.markdown"}, {"a.md", "A.markdown"}} {
		t.Run(strings.Join(names, "-"), func(t *testing.T) {
			src := t.TempDir()
			for _, name := range names {
				writeFile(t, src, name, "# Example")
			}
			out := t.TempDir()
			writeFile(t, out, "index.html", "original")
			writeFile(t, out, exportMarker, "")
			for _, clean := range []bool{false, true} {
				if err := exportTo(t, src, out, exportOptions{Clean: clean}); err == nil {
					t.Errorf("clean = %v: expected collision", clean)
				}
				if got := readOut(t, out, "index.html"); got != "original" {
					t.Errorf("clean = %v: existing output changed", clean)
				}
			}
		})
	}
}

func TestExportRejectsOutputSymlinks(t *testing.T) {
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "site")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.html")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(out, "index.html")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := exportTo(t, src, out, exportOptions{}); err == nil {
		t.Error("expected error for output symlink outside directory")
	}
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "original" {
		t.Errorf("outside file = %q, error = %v", data, err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(src, alias); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{alias, filepath.Join(alias, "site")} {
		if err := exportTo(t, src, target, exportOptions{}); err == nil {
			t.Errorf("expected error for output %q", target)
		}
	}
}

func TestCleanExportRejectsRepositoryRoot(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	if err := os.Mkdir(filepath.Join(out, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, out, exportMarker, "")
	writeFile(t, out, "important.txt", "keep")
	if err := exportTo(t, src, out, exportOptions{Clean: true}); err == nil {
		t.Fatal("expected error for Git repository root")
	}
	readOut(t, out, "important.txt")
}

func TestExportSubcommandClean(t *testing.T) {
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "site")
	writeFile(t, src, "a.md", "# A")
	for _, clean := range []bool{false, true} {
		cmd := newCommandWithOpener(nil)
		args := []string{"export", "--output", out, src}
		if clean {
			args = append(args, "--clean")
		}
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	readOut(t, out, "a.html")
}

func TestExportDirectoryIndexes(t *testing.T) {
	out := testExport(t, map[string]string{"top.md": "x", "sub/in.md": "y", ".hidden/h.md": "z", "notes.txt": "n"})
	assertContains(t, readOut(t, out, "index.html"), `href="top.html"`, `href="sub/index.html"`)
	assertContains(t, readOut(t, out, "sub/index.html"), `href="in.html"`)
	if strings.Contains(readOut(t, out, "index.html"), `href=".hidden/`) {
		t.Error("hidden directory listed")
	}
	for _, name := range []string{".hidden", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(out, name)); err == nil {
			t.Errorf("%s exported", name)
		}
	}
}

func TestExportCopiesImages(t *testing.T) {
	out := testExport(t, map[string]string{"img/p.png": "PNG", "a.md": "![p](img/p.png)"})
	if got := readOut(t, out, "img/p.png"); got != "PNG" {
		t.Errorf("image = %q", got)
	}
}

func TestExportMermaidAssets(t *testing.T) {
	out := testExport(t, map[string]string{"d/a.md": "```mermaid\ngraph TD; A-->B\n```"})
	assertContains(t, readOut(t, out, "d/a.html"), `src="../_browsemd/mermaid.min.js"`, `src="../_browsemd/render-mermaid.js"`)
	readOut(t, out, "_browsemd/mermaid.min.js")
	readOut(t, out, "_browsemd/render-mermaid.js")
}

func TestExportRejectsOverlappingDirectories(t *testing.T) {
	parent := t.TempDir()
	src := filepath.Join(parent, "src")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, root)
	for name, out := range map[string]string{
		"inside source": filepath.Join(src, "site"),
		"same":          src,
		"parent":        parent,
		"grandparent":   filepath.Dir(parent),
	} {
		t.Run(name, func(t *testing.T) {
			if err := exportSite(root, out, exportOptions{}); err == nil {
				t.Fatal("expected error")
			}
		})
	}
	if _, err := os.Stat(filepath.Join(parent, "index.html")); err == nil {
		t.Error("files written into parent directory")
	}
}

func TestExportCommand(t *testing.T) {
	src := t.TempDir()
	writeFile(t, src, "a.md", "# A")
	out := filepath.Join(t.TempDir(), "site")
	cmd := newCommand()
	cmd.SetArgs([]string{"export", "--output", out, src})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	assertContains(t, readOut(t, out, "a.html"), "<h1 id=\"a\">A</h1>")
}

func TestExportCommandMissingSource(t *testing.T) {
	cmd := newCommand()
	cmd.SetArgs([]string{"export", "--output", t.TempDir(), filepath.Join(t.TempDir(), "missing")})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "open directory") {
		t.Fatalf("error = %v", err)
	}
}

func TestExportRewritesDirectoryLinks(t *testing.T) {
	out := testExport(t, map[string]string{
		"a.md":     "[d](sub) [e](sub/) [f](.) [g](sub#x) [missing](nope)",
		"sub/s.md": "[up](..) [self](../sub/)",
	})
	assertContains(t, readOut(t, out, "a.html"),
		`href="sub/index.html"`, `href="sub/index.html"`, `href="index.html"`, `href="sub/index.html#x"`, `href="nope"`)
	assertContains(t, readOut(t, out, "sub/s.html"), `href="../index.html"`, `href="../sub/index.html"`)
}

func exportTo(t *testing.T, src, out string, opts exportOptions) error {
	t.Helper()
	root, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, root)
	return exportSite(root, out, opts)
}

func TestExportCleanRemovesStaleFiles(t *testing.T) {
	src := t.TempDir()
	writeFile(t, src, "a.md", "# A")
	out := filepath.Join(t.TempDir(), "site")
	if err := exportTo(t, src, out, exportOptions{}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, out, "stale.html", "old")
	if err := exportTo(t, src, out, exportOptions{}); err != nil {
		t.Fatal(err)
	}
	readOut(t, out, "stale.html") // kept without Clean
	if err := exportTo(t, src, out, exportOptions{Clean: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "stale.html")); err == nil {
		t.Error("stale file kept")
	}
	readOut(t, out, "a.html")
}

func TestExportCleanRefusesUnmarkedDirectory(t *testing.T) {
	src := t.TempDir()
	writeFile(t, src, "a.md", "# A")
	out := t.TempDir()
	writeFile(t, out, "precious.txt", "keep")
	if err := exportTo(t, src, out, exportOptions{Clean: true}); err == nil {
		t.Fatal("expected error")
	}
	readOut(t, out, "precious.txt")
}

func TestExportCleanAllowsEmptyDirectory(t *testing.T) {
	src := t.TempDir()
	writeFile(t, src, "a.md", "# A")
	out := t.TempDir()
	if err := exportTo(t, src, out, exportOptions{Clean: true}); err != nil {
		t.Fatal(err)
	}
	readOut(t, out, "a.html")
}

func TestExportCleanChecksOverlapBeforeDeleting(t *testing.T) {
	src := t.TempDir()
	writeFile(t, src, "a.md", "# A")
	writeFile(t, src, exportMarker, "")
	if err := exportTo(t, src, src, exportOptions{Clean: true}); err == nil {
		t.Fatal("expected error")
	}
	readOut(t, src, "a.md")
}

func TestExportSidebarScript(t *testing.T) {
	out := testExport(t, map[string]string{"d/a.md": "# A"})
	assertContains(t, readOut(t, out, "d/a.html"), `src="../_browsemd/sidebar.js"`)
	readOut(t, out, "_browsemd/sidebar.js")
}

func TestExportSidebarSubdirectories(t *testing.T) {
	out := testExport(t, map[string]string{"d/a.md": "# A", "d/sub/b.md": "# B"})
	assertContains(t, readOut(t, out, "d/a.html"), `href="sub/index.html">sub/</a>`, `href="#subdirectories"`)
}
