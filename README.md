# browsemd

A local, on-demand Markdown browser written in Go.

![browsemd showing a Markdown document and file sidebar](assets/screenshot.png)

## Usage

```sh
go run . /path/to/markdown
```

The server opens in your default browser automatically, starting at `README.md`
if the directory has one. Use `--no-open` to
disable this, or open the printed URL manually if the browser cannot be opened.
The directory defaults to the current directory. Browse subdirectories and
select a `.md` or `.markdown` file to render
it. Open pages receive Server-Sent Events and refresh within about a second
when the document, or a Markdown file, image or subdirectory beside it, is added, changed or
removed (scroll position is normally restored by the browser). Refreshing is
paused while the tab is hidden. No generated HTML is written to disk.
Document pages include a left-hand panel listing Markdown files in the same
directory. Labels use each document's first H1 heading, falling back to its
filename. The current document is highlighted; use "Hide Markdown files" or
"Show Markdown files" in the navigation to toggle the panel. On small screens
the panel appears above the content.

```sh
go build -o browsemd .
./browsemd --addr 127.0.0.1:9000 /path/to/markdown
```

The CLI is built with [Cobra](https://github.com/spf13/cobra). Flags can appear
before or after the directory argument. Use `--help` for usage or
`--addr` to override the listen address (default `127.0.0.1:0`, which lets the
OS choose a free port); the actual URL is printed
at startup. Stop with Ctrl-C.

## Static export

```sh
browsemd export --output ./site /path/to/markdown
```

Writes a static copy of what the browser shows, ready to publish: each directory
becomes `index.html`, each Markdown file becomes `.html` (relative links between
Markdown files are rewritten to match), and images are copied. All links are
relative, so the site works under any path. Live reload is omitted; Mermaid
scripts are copied to `_browsemd/` when a diagram is used. The export fails if
two sources would produce the same file (`a.md` and `a.markdown`, or an
`index.md` beside a directory listing) or if the output and source directories
overlap. Files that cannot be exported, such as Markdown over 10 MiB, are
skipped and not linked. Links to directories (`sub`, `sub/`) point at the
exported `index.html`.

Existing files in the output directory are kept, so a deleted or renamed
document would stay published. Add `--clean` to empty the output directory
first. It refuses to touch a non-empty directory that browsemd did not create
(every export writes a `.browsemd-export` marker file), and it checks for
overlap with the source before deleting anything.
Export rendering is staged before touching the destination, so a rendering
failure leaves existing output intact. Cleaning a Git repository root or a
directory containing the current or home directory is refused. The output
directory itself must not be a symlink.
Exporting does not open a browser.
To browse a directory named `export`, specify it as `./export`.

## Rendering and file access

- Supports GitHub-flavored Markdown: tables, task lists, strikethrough, and
  fenced code blocks. Language-tagged blocks (for example, `python` and
  `javascript`) receive server-side syntax highlighting with light and dark
  themes; unknown languages remain plain code. Headings have IDs for fragment links.
- Fenced `mermaid` code blocks are rendered as diagrams in the browser. Mermaid
  11.12.3 is bundled for offline use (see [license](assets/mermaid-LICENSE));
  JavaScript is required. Use the controls above each diagram to zoom in or out
  and reset its size; enlarged diagrams can be scrolled horizontally and
  vertically, including with the keyboard. Invalid diagrams retain their source
  with an error message.
- Relative Markdown links and local PNG, JPEG, GIF, WebP, AVIF, ICO, and SVG images
  resolve relative to the document. Encode spaces and special URL characters
  in Markdown destinations (for example, `notes%20today.md`).
- SVG files are sandboxed when opened directly; scripts and external resources
  inside them are blocked.
- Markdown files larger than 10 MiB are rejected (HTTP 413); the sidebar still
  lists them by filename. Sidebar titles are cached until the file changes.
- Directory listings and the sidebar sort names case-insensitively.
- Raw HTML and unsafe link destinations are disabled. Remote images and scripts
  are blocked by the page's content security policy.
- Only Markdown files and the listed image formats are served. Hidden paths
  are unavailable, and filesystem access is confined to the selected directory,
  including symlink targets. Non-hidden symlinked Markdown files inside the
  directory are supported; symlinked directories are not listed.
- There is no authentication. The default bind address is loopback; binding to
  a public address makes the selected documents available to others.

## Tests

```sh
go test ./...
```

## TODO

- **Live-reload polling.** Each open tab recomputes a directory fingerprint
  (a `ReadDir`, a `Stat` per entry and a SHA-256) every second. Share one
  watcher per directory between tabs, ideally with `fsnotify`, or at least one
  shared poller.
- **Export sidebar.** Exporting rebuilds each page's sidebar from the directory
  listing, which costs a `Stat` per sibling per page (O(n²) per directory). Build
  the sidebar once per directory and reuse it, then consider rendering pages
  with a bounded worker pool.

## Releases

Releases are built with [GoReleaser](https://goreleaser.com/) for Linux and macOS
on amd64 and arm64. Create and push a version tag to publish a
release:

```sh
git tag v0.1.0
git push origin v0.1.0
```

### Verifying a release

Each release includes `checksums.txt`, signed with
[cosign](https://github.com/sigstore/cosign) using keyless signing from the
release workflow, and an SBOM for each archive. To verify a download:

```sh
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp 'https://github.com/bigkevmcd/browsemd/\.github/workflows/release\.yml@.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum -c checksums.txt --ignore-missing
```

`browsemd --version` prints the release version.
