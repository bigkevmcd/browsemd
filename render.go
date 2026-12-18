package main

import (
	"bytes"
	"embed"
	"fmt"
	"html"
	"html/template"
	"log"
	"net/http"
	"path"
	"strings"
	"sync"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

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

// syntaxCSS is the highlighting stylesheet. It never changes, so it is built
// once rather than on every page render.
var syntaxCSS = sync.OnceValues(buildSyntaxCSS)

func buildSyntaxCSS() (template.CSS, error) {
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

type page struct {
	Title   string
	Parent  string
	IsDir   bool
	Entries []entry
	Content template.HTML
	Mermaid bool
	Sidebar []documentLink
	Subdirs []entry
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
	p.Subdirs, err = b.subdirectoryLinks(name)
	if err != nil {
		return page{}, fmt.Errorf("%w: %w", errSidebar, err)
	}
	return p, nil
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

//go:embed assets/page.html
var templateFS embed.FS

var pageTemplate = template.Must(template.New("page.html").Funcs(template.FuncMap{"syntaxCSS": syntaxCSS}).ParseFS(templateFS, "assets/page.html"))
