package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yuin/goldmark"
)

type browser struct {
	root     *os.Root
	markdown goldmark.Markdown
	titles   titleCache
	static   bool
}

func newBrowser(root *os.Root) *browser {
	return &browser{root: root, markdown: newMarkdown(false, nil)}
}

type entry struct {
	Name string
	URL  string
	Dir  bool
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

// isVisiblePath reports whether name is a clean root-relative path none of
// whose components are hidden.
func isVisiblePath(name string) bool {
	if !fs.ValidPath(name) {
		return false
	}
	for component := range strings.SplitSeq(name, "/") {
		if component != "." && isHiddenName(component) {
			return false
		}
	}
	return true
}

// requestName converts a URL path into a cleaned root-relative name. It
// reports false for paths that are invalid or refer to hidden entries.
func requestName(urlPath string) (string, bool) {
	name := strings.TrimSuffix(strings.TrimPrefix(urlPath, "/"), "/")
	if name == "" {
		return ".", true
	}
	if !isVisiblePath(name) {
		return "", false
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

// sortedEntries reads the directory dir, sorted by name.
func (b *browser) sortedEntries(dir string) ([]fs.DirEntry, error) {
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
	return items, nil
}

// subdirectoryLinks lists the visible subdirectories of current's directory.
func (b *browser) subdirectoryLinks(current string) ([]entry, error) {
	dir := path.Dir(current)
	items, err := b.sortedEntries(dir)
	if err != nil {
		return nil, err
	}
	var links []entry
	for _, item := range items {
		if !item.IsDir() || isHiddenName(item.Name()) {
			continue
		}
		u := fileURL(path.Join(dir, item.Name()), true)
		if b.static {
			u = staticURL(item.Name(), true)
		}
		links = append(links, entry{Name: item.Name(), URL: u, Dir: true})
	}
	return links, nil
}

func (b *browser) documentLinks(current string) ([]documentLink, error) {
	dir := path.Dir(current)
	items, err := b.sortedEntries(dir)
	if err != nil {
		return nil, err
	}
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
	if title, ok := b.titles.get(name, info); ok {
		return title, nil
	}
	file, err := b.root.Open(name)
	if err != nil {
		return "", err
	}
	defer closeLogged(file, name)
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

// isEscapeError reports whether err comes from os.Root refusing a path, such
// as a symlink, that resolves outside the root. The os package has no exported
// sentinel for this, so the message is matched.
func isEscapeError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}
