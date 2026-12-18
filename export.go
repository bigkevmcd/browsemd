package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// staticAssetsDir holds the bundled scripts in an exported site. It avoids a
// leading dot because many static hosts ignore dot-directories.
const staticAssetsDir = "_browsemd"

// exportMarker is written to every export so that --clean can recognise a
// directory it is safe to empty.
const exportMarker = ".browsemd-export"

type exportOptions struct {
	// Clean removes the previous export from the output directory first.
	Clean bool
}

func runExport(dir, out string, opts exportOptions) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer closeLogged(root, "root directory")
	if err := exportSite(root, out, opts); err != nil {
		return err
	}
	log.Printf("Exported %s to %s", root.Name(), out)
	return nil
}

// exportSite renders everything browsemd would serve from root into out as
// static files: directories become index.html, Markdown files become .html,
// and images are copied. All links are relative so the site can be hosted
// under any path.
func exportSite(root *os.Root, out string, opts exportOptions) error {
	if out == "" {
		return errors.New("output directory must not be empty")
	}
	src, err := resolvePath(root.Name())
	if err != nil {
		return err
	}
	dst, err := resolvePath(out)
	if err != nil {
		return err
	}
	outputInSource, err := pathContains(src, dst)
	if err != nil {
		return err
	}
	sourceInOutput, err := pathContains(dst, src)
	if err != nil {
		return err
	}
	if outputInSource || sourceInOutput {
		return errors.New("output and source directories must not overlap")
	}
	if info, err := os.Lstat(filepath.Clean(out)); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("output directory must not be a symlink")
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if opts.Clean {
		if err := validateCleanOutput(dst); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(filepath.Dir(dst), ".browsemd-stage-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(temp); err != nil {
			log.Printf("remove staging directory %q: %v", temp, err)
		}
	}()
	stage := filepath.Join(temp, "site")
	if err := os.Mkdir(stage, 0o755); err != nil {
		return err
	}
	b := &browser{root: root, static: true}
	b.markdown = newMarkdown(true, b.isDirectory)
	e := &exporter{browser: b, out: stage}
	if err := e.dir("."); err != nil {
		return err
	}
	if err := e.write(path.Join(staticAssetsDir, "sidebar.js"), sidebarScript); err != nil {
		return err
	}
	if e.mermaid {
		for name, data := range map[string][]byte{"mermaid.min.js": mermaidScript, "render-mermaid.js": renderMermaidScript} {
			if err := e.write(path.Join(staticAssetsDir, name), data); err != nil {
				return err
			}
		}
	}
	if err := e.write(exportMarker, nil); err != nil {
		return err
	}
	if opts.Clean {
		return replaceExport(stage, dst)
	}
	return mergeExport(stage, dst)
}

// validateCleanOutput refuses to replace an unrelated non-empty directory.
func validateCleanOutput(dir string) error {
	cwd, err := resolvePath(".")
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	home, err = resolvePath(home)
	if err != nil {
		return err
	}
	containsCWD, err := pathContains(dir, cwd)
	if err != nil {
		return err
	}
	containsHome, err := pathContains(dir, home)
	if err != nil {
		return err
	}
	if containsCWD || containsHome {
		return errors.New("output directory must not contain the current or home directory")
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		return errors.New("output directory must not be a Git repository root")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, exportMarker)); err != nil {
		return fmt.Errorf("refusing to clean %s: not empty and not a browsemd export", dir)
	}
	return nil
}

func replaceExport(stage, dst string) error {
	info, err := os.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return os.Rename(stage, dst)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("output path must be a directory")
	}
	backup, err := os.MkdirTemp(filepath.Dir(dst), ".browsemd-backup-")
	if err != nil {
		return err
	}
	if err := os.Remove(backup); err != nil {
		return err
	}
	if err := os.Rename(dst, backup); err != nil {
		return err
	}
	if err := os.Rename(stage, dst); err != nil {
		if restoreErr := os.Rename(backup, dst); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore previous output from %q: %w", backup, restoreErr))
		}
		return err
	}
	if err := os.RemoveAll(backup); err != nil {
		return fmt.Errorf("remove previous output %q: %w", backup, err)
	}
	return nil
}

func mergeExport(stage, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer closeLogged(root, "output directory")
	return filepath.WalkDir(stage, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(stage, name)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return root.MkdirAll(rel, 0o755)
		}
		in, err := os.Open(name)
		if err != nil {
			return err
		}
		defer closeLogged(in, name)
		out, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		return errors.Join(copyErr, out.Close())
	})
}

// resolvePath returns an absolute path with symlinks resolved. The path need
// not exist: the nearest existing ancestor is resolved and the rest appended.
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	existing, rest := abs, ""
	for {
		resolved, err := filepath.EvalSymlinks(existing)
		if err == nil {
			return filepath.Join(resolved, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(existing) == existing {
			return "", err
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = filepath.Dir(existing)
	}
}

// pathContains reports whether child is dir or lies beneath it. Both must be
// absolute and cleaned.
func pathContains(dir, child string) (bool, error) {
	rel, err := filepath.Rel(dir, child)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true, nil
	}
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for {
		childInfo, err := os.Stat(child)
		if err == nil && os.SameFile(info, childInfo) {
			return true, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		parent := filepath.Dir(child)
		if parent == child {
			return false, nil
		}
		child = parent
	}
}

type exporter struct {
	*browser
	out     string
	mermaid bool
	claimed map[string]string // output name -> source it was produced from
}

// claim records that source produces the output file name, failing if a
// different source already does, which would silently overwrite it.
func (e *exporter) claim(name, source string) error {
	name = strings.ToLower(name)
	if other, ok := e.claimed[name]; ok && other != source {
		return fmt.Errorf("%s and %s both produce %s", other, source, name)
	}
	if e.claimed == nil {
		e.claimed = make(map[string]string)
	}
	e.claimed[name] = source
	return nil
}

func (e *exporter) write(name string, data []byte) error {
	target := filepath.Join(e.out, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0o644)
}

func (e *exporter) page(name, source string, p page) error {
	if err := e.claim(name, source); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := pageTemplate.Execute(&buf, p); err != nil {
		return fmt.Errorf("render page %q: %w", name, err)
	}
	return e.write(name, buf.Bytes())
}

func (e *exporter) dir(name string) error {
	d, err := e.root.Open(name)
	if err != nil {
		return err
	}
	items, err := d.ReadDir(-1)
	closeLogged(d, name)
	if err != nil {
		return err
	}
	if err := e.page(path.Join(name, "index.html"), name+"/ (directory listing)", e.directoryPage(name, items)); err != nil {
		return err
	}
	for _, item := range items {
		child := path.Join(name, item.Name())
		if isHiddenName(item.Name()) {
			continue
		}
		switch {
		case item.IsDir():
			err = e.dir(child)
		case isMarkdown(item.Name()):
			err = e.markdownFile(child)
		case imageType(item.Name()) != "":
			err = e.image(child)
		}
		if isEscapeError(err) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// openRegular opens name if it is a regular file. Stat comes first because
// opening a FIFO would block indefinitely. ok is false, with no error, when
// name is not a regular file.
func (b *browser) openRegular(name string) (f *os.File, ok bool, err error) {
	info, err := b.root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, err
	}
	f, err = b.root.Open(name)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// regularSource reads name if it is a regular file within the size limit.
// ok is false when the file should be skipped.
func (e *exporter) regularSource(name string) (data []byte, ok bool, err error) {
	f, ok, err := e.openRegular(name)
	if err != nil || !ok {
		return nil, false, err
	}
	defer closeLogged(f, name)
	data, err = readLimited(f)
	if errors.Is(err, errTooLarge) {
		log.Printf("skipping %q: %v", name, err)
		return nil, false, nil
	}
	return data, err == nil, err
}

func (e *exporter) markdownFile(name string) error {
	source, ok, err := e.regularSource(name)
	if err != nil || !ok {
		return err
	}
	p, err := e.markdownPage(name, source)
	if err != nil {
		return fmt.Errorf("render %q: %w", name, err)
	}
	e.mermaid = e.mermaid || p.Mermaid
	return e.page(staticName(name), name, p)
}

func (e *exporter) image(name string) error {
	f, ok, err := e.openRegular(name)
	if err != nil || !ok {
		return err
	}
	defer closeLogged(f, name)
	if err := e.claim(name, name); err != nil {
		return err
	}
	target := filepath.Join(e.out, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	out, err := os.Create(target)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, f)
	return errors.Join(copyErr, out.Close())
}

// staticName maps a Markdown path to its exported HTML path.
func staticName(name string) string {
	return strings.TrimSuffix(name, path.Ext(name)) + ".html"
}

// staticURL is the relative link to a sibling entry in an exported site.
func staticURL(name string, dir bool) string {
	if dir {
		return (&url.URL{Path: name + "/index.html"}).String()
	}
	if isMarkdown(name) {
		name = staticName(name)
	}
	return (&url.URL{Path: name}).String()
}

// relativeRoot returns the "../" prefix leading from name's page to the site
// root. A directory's page is its index.html, so it is one level deeper than
// a file with the same path.
func relativeRoot(name string, dir bool) string {
	depth := strings.Count(name, "/")
	if dir && name != "." {
		depth++
	}
	return strings.Repeat("../", depth)
}

// docDirKey carries the directory of the document being rendered, so link
// rewriting can resolve relative destinations.
var docDirKey = parser.NewContextKey()

// isDirectory reports whether name is a visible directory inside the root.
func (b *browser) isDirectory(name string) bool {
	if !isVisiblePath(name) {
		return false
	}
	info, err := b.root.Stat(name)
	return err == nil && info.IsDir()
}

// linkRewriter points relative links at the exported files: Markdown files
// become .html and directories become their index.html.
type linkRewriter struct {
	isDir func(name string) bool
}

func (l linkRewriter) Transform(doc *ast.Document, reader text.Reader, pc parser.Context) {
	docDir, _ := pc.Get(docDirKey).(string)
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if link, ok := n.(*ast.Link); ok && entering {
			link.Destination = rewriteLink(link.Destination, docDir, l.isDir)
		}
		return ast.WalkContinue, nil
	})
}

func rewriteLink(dest []byte, docDir string, isDir func(string) bool) []byte {
	u, err := url.Parse(string(dest))
	if err != nil || u.IsAbs() || u.Host != "" || u.Path == "" || strings.HasPrefix(u.Path, "/") {
		return dest
	}
	switch {
	case isMarkdown(u.Path):
		u.Path = staticName(u.Path)
	case docDir != "" && isDir != nil && isDir(path.Join(docDir, u.Path)):
		u.Path = path.Join(u.Path, "index.html")
	default:
		return dest
	}
	u.RawPath = ""
	return []byte(u.String())
}
