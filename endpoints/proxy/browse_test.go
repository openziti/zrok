package proxy

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp/fileserver"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/html"
)

// upstreamBrowseTemplate is the listing template of the caddy version in go.mod. package
// variables are initialized before this package's init replaces fileserver.BrowseTemplate.
var upstreamBrowseTemplate = fileserver.BrowseTemplate

// startCaddyWebBackend runs the web backend mode, the path taken by 'zrok2 share --backend-mode
// web', with the configuration NewCaddyWebBackend builds. only two things are changed in it: the
// listener is a loopback address instead of a ziti service, and caddy's storage is a temporary
// directory, because caddy resolves its default storage in the real home directory at startup.
func startCaddyWebBackend(t *testing.T, root string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))

	previousWriter, previousRequests := loggingRequests, middlewareRequests
	t.Cleanup(func() {
		SetCaddyLoggingWriter(previousWriter)
		middlewareRequests = previousRequests
	})
	SetCaddyLoggingWriter(nil)

	backend, err := NewCaddyWebBackend(&CaddyWebBackendConfig{WebRoot: root, ShrToken: "browsetest"})
	require.NoError(t, err)

	addr := freeLoopbackAddr(t)
	var httpApp map[string]any
	require.NoError(t, json.Unmarshal(backend.caddyCfg.AppsRaw["http"], &httpApp))
	server := httpApp["servers"].(map[string]any)["static"].(map[string]any)
	require.Equal(t, []any{"zrok/browsetest"}, server["listen"])
	server["listen"] = []string{"tcp/" + addr}
	backend.caddyCfg.AppsRaw["http"] = caddyconfig.JSON(httpApp, nil)
	backend.caddyCfg.StorageRaw = caddyconfig.JSON(map[string]string{
		"module": "file_system",
		"root":   filepath.Join(home, "storage"),
	}, nil)

	t.Cleanup(func() { _ = backend.Stop() })
	require.NoError(t, backend.Run())
	require.NotNil(t, caddy.ActiveContext().Storage())
	return "http://" + addr
}

// forEachDefaultListing runs fn against both ways a share gets the default listing template.
func forEachDefaultListing(t *testing.T, root string, fn func(t *testing.T, base string)) {
	t.Run("web", func(t *testing.T) {
		fn(t, startCaddyWebBackend(t, root))
	})
	t.Run("caddyfile", func(t *testing.T) {
		base, _ := startCaddyfileBackend(t, "", fmt.Sprintf("\troot * %s\n\tfile_server browse\n", root))
		fn(t, base)
	})
}

func writeBrowseFile(t *testing.T, root, name string, content []byte) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, content, 0600))
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 3))))
	return buf.Bytes()
}

type browseResponse struct {
	status int
	header http.Header
	body   []byte
}

// browseGet makes one request without following redirects. headers are name, value pairs.
func browseGet(t *testing.T, target string, headers ...string) browseResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	require.NoError(t, err)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return browseResponse{status: resp.StatusCode, header: resp.Header, body: body}
}

type listingPage struct {
	browseResponse
	url *url.URL
	doc *html.Node
}

func getListing(t *testing.T, target string, headers ...string) *listingPage {
	t.Helper()
	resp := browseGet(t, target, append([]string{"Accept", "text/html"}, headers...)...)
	require.Equal(t, http.StatusOK, resp.status)
	require.Equal(t, "text/html; charset=utf-8", resp.header.Get("Content-Type"))
	u, err := url.Parse(target)
	require.NoError(t, err)
	doc, err := html.Parse(bytes.NewReader(resp.body))
	require.NoError(t, err)
	return &listingPage{browseResponse: resp, url: u, doc: doc}
}

// resolve turns a reference on the page into the URL a browser would request for it.
func (p *listingPage) resolve(t *testing.T, ref string) string {
	t.Helper()
	u, err := p.url.Parse(ref)
	require.NoError(t, err)
	return u.String()
}

func findNodes(n *html.Node, match func(*html.Node) bool) []*html.Node {
	var found []*html.Node
	for d := range n.Descendants() {
		if d.Type == html.ElementNode && match(d) {
			found = append(found, d)
		}
	}
	return found
}

func byTag(tag string) func(*html.Node) bool {
	return func(n *html.Node) bool { return n.Data == tag }
}

func byClass(class string) func(*html.Node) bool {
	return func(n *html.Node) bool {
		for _, c := range strings.Fields(attr(n, "class")) {
			if c == class {
				return true
			}
		}
		return false
	}
}

func attr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}

func textOf(n *html.Node) string {
	var b strings.Builder
	for d := range n.Descendants() {
		if d.Type == html.TextNode {
			b.WriteString(d.Data)
		}
	}
	return b.String()
}

type listedEntry struct{ name, href string }

// entries returns the listed items in page order, from either layout.
func (p *listingPage) entries() []listedEntry {
	var entries []listedEntry
	for _, a := range findNodes(p.doc, byTag("a")) {
		for _, n := range findNodes(a, byClass("name")) {
			entries = append(entries, listedEntry{name: textOf(n), href: attr(a, "href")})
		}
	}
	return entries
}

func (p *listingPage) names() []string {
	var names []string
	for _, e := range p.entries() {
		names = append(names, e.name)
	}
	return names
}

func TestCaddyWebBackendListsDirectories(t *testing.T) {
	root := t.TempDir()
	writeBrowseFile(t, root, "top.txt", []byte("top"))
	writeBrowseFile(t, root, "docs/guide.txt", []byte("guide"))
	writeBrowseFile(t, root, "docs/api v1/ref.txt", []byte("reference"))
	base := startCaddyWebBackend(t, root)

	t.Run("root", func(t *testing.T) {
		page := getListing(t, base+"/")
		require.Equal(t, []listedEntry{{"docs/", "./docs/"}, {"top.txt", "./top.txt"}}, page.entries())
		require.Empty(t, findNodes(page.doc, byClass("go-up")), "the share root has no parent")
	})

	t.Run("nested", func(t *testing.T) {
		page := getListing(t, base+"/docs/api%20v1/")
		require.Equal(t, []listedEntry{{"ref.txt", "./ref.txt"}}, page.entries())

		var up []string
		for _, a := range findNodes(page.doc, byTag("a")) {
			if len(findNodes(a, byClass("go-up"))) > 0 {
				up = append(up, page.resolve(t, attr(a, "href")))
			}
		}
		require.Equal(t, []string{base + "/docs/"}, up)
		require.Equal(t, []string{"api v1/", "guide.txt"}, getListing(t, up[0]).names())
	})

	t.Run("breadcrumbs", func(t *testing.T) {
		page := getListing(t, base+"/docs/api%20v1/")
		heading := findNodes(page.doc, byTag("h1"))
		require.Len(t, heading, 1)
		var crumbs [][2]string
		for _, a := range findNodes(heading[0], byTag("a")) {
			crumbs = append(crumbs, [2]string{textOf(a), page.resolve(t, attr(a, "href"))})
		}
		require.Equal(t, [][2]string{
			{"/", base + "/"},
			{"docs", base + "/docs/"},
			{"api v1", base + "/docs/api%20v1/"},
		}, crumbs)
	})

	t.Run("redirects", func(t *testing.T) {
		resp := browseGet(t, base+"/docs/api%20v1")
		require.Equal(t, http.StatusPermanentRedirect, resp.status)
		page := &listingPage{url: mustParseURL(t, base+"/docs/api%20v1")}
		require.Equal(t, base+"/docs/api%20v1/", page.resolve(t, resp.header.Get("Location")))

		resp = browseGet(t, base+"/top.txt/")
		require.Equal(t, http.StatusPermanentRedirect, resp.status)
		page = &listingPage{url: mustParseURL(t, base+"/top.txt/")}
		require.Equal(t, base+"/top.txt", page.resolve(t, resp.header.Get("Location")))
	})

	t.Run("missing", func(t *testing.T) {
		require.Equal(t, http.StatusNotFound, browseGet(t, base+"/no-such-directory/").status)
	})
}

func mustParseURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	require.NoError(t, err)
	return u
}

func TestCaddyWebBackendServesIndexFilesAndDownloads(t *testing.T) {
	root := t.TempDir()
	index := []byte("<!doctype html><title>site</title>own index")
	binary := bytes.Repeat([]byte{0, 1, 2, 0xff}, 5000)
	writeBrowseFile(t, root, "site/index.html", index)
	writeBrowseFile(t, root, "site/index.txt", []byte("second choice"))
	writeBrowseFile(t, root, "text/index.txt", []byte("text index"))
	writeBrowseFile(t, root, "files/data.bin", binary)
	writeBrowseFile(t, root, "files/notes.txt", []byte("notes"))
	base := startCaddyWebBackend(t, root)

	for target, body := range map[string][]byte{"/site/": index, "/text/": []byte("text index")} {
		resp := browseGet(t, base+target)
		require.Equal(t, http.StatusOK, resp.status, target)
		require.Equal(t, body, resp.body, target)
		require.Empty(t, resp.header.Get("Content-Security-Policy"), "the listing's policy must not reach the share's own pages")
	}

	resp := browseGet(t, base+"/files/data.bin")
	require.Equal(t, http.StatusOK, resp.status)
	require.Equal(t, binary, resp.body)
	require.NotEmpty(t, resp.header.Get("Etag"))

	resp = browseGet(t, base+"/files/notes.txt")
	require.Equal(t, "text/plain; charset=utf-8", resp.header.Get("Content-Type"))
	require.Equal(t, "notes", string(resp.body))

	resp = browseGet(t, base+"/files/data.bin", "Range", "bytes=4-7")
	require.Equal(t, http.StatusPartialContent, resp.status)
	require.Equal(t, binary[4:8], resp.body)
}

func TestCaddyWebBackendSortsListings(t *testing.T) {
	root := t.TempDir()
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, f := range []struct {
		name string
		size int
		age  time.Duration
	}{
		{"alpha.txt", 300, 2 * time.Hour},
		{"Bravo.txt", 100, 1 * time.Hour},
		{"delta.txt", 200, 3 * time.Hour},
	} {
		writeBrowseFile(t, root, f.name, make([]byte, f.size))
		require.NoError(t, os.Chtimes(filepath.Join(root, f.name), stamp.Add(-f.age), stamp.Add(-f.age)))
	}
	require.NoError(t, os.Mkdir(filepath.Join(root, "charlie"), 0700))
	require.NoError(t, os.Chtimes(filepath.Join(root, "charlie"), stamp, stamp))
	base := startCaddyWebBackend(t, root)

	for _, tc := range []struct {
		query string
		names []string
	}{
		{"", []string{"charlie/", "alpha.txt", "Bravo.txt", "delta.txt"}},
		{"?sort=namedirfirst&order=desc", []string{"delta.txt", "Bravo.txt", "alpha.txt", "charlie/"}},
		{"?sort=name&order=asc", []string{"alpha.txt", "Bravo.txt", "charlie/", "delta.txt"}},
		{"?sort=name&order=desc", []string{"delta.txt", "charlie/", "Bravo.txt", "alpha.txt"}},
		{"?sort=size&order=asc", []string{"charlie/", "Bravo.txt", "delta.txt", "alpha.txt"}},
		{"?sort=size&order=desc", []string{"alpha.txt", "delta.txt", "Bravo.txt", "charlie/"}},
		{"?sort=time&order=asc", []string{"delta.txt", "alpha.txt", "Bravo.txt", "charlie/"}},
		{"?sort=time&order=desc", []string{"charlie/", "Bravo.txt", "alpha.txt", "delta.txt"}},
		{"?sort=name&order=asc&limit=2&offset=1", []string{"Bravo.txt", "charlie/"}},
	} {
		for _, layout := range []string{"list", "grid"} {
			query := tc.query + "&layout=" + layout
			if tc.query == "" {
				query = "?layout=" + layout
			}
			require.Equal(t, tc.names, getListing(t, base+"/"+query).names(), query)
		}
	}

	// the headings offer the opposite order for the active column, and the choice is kept in cookies.
	page := getListing(t, base+"/?sort=size&order=asc")
	require.Contains(t, pageLinks(page, "th"), "?sort=size&order=desc")
	require.Contains(t, pageLinks(page, "th"), "?sort=time&order=asc")
	var cookies []string
	for _, c := range (&http.Response{Header: page.header}).Cookies() {
		cookies = append(cookies, c.Name+"="+c.Value)
	}
	require.ElementsMatch(t, []string{"sort=size", "order=asc"}, cookies)
	page = getListing(t, base+"/", "Cookie", strings.Join(cookies, "; "))
	require.Equal(t, []string{"charlie/", "Bravo.txt", "delta.txt", "alpha.txt"}, page.names())
}

// pageLinks returns the links inside every element with the given tag.
func pageLinks(page *listingPage, tag string) []string {
	var links []string
	for _, n := range findNodes(page.doc, byTag(tag)) {
		for _, a := range findNodes(n, byTag("a")) {
			links = append(links, attr(a, "href"))
		}
	}
	return links
}

func TestCaddyWebBackendListAndGridLayouts(t *testing.T) {
	root := t.TempDir()
	picture := pngBytes(t)
	writeBrowseFile(t, root, "picture.png", picture)
	writeBrowseFile(t, root, "modern.avif", []byte("not decoded by the test"))
	writeBrowseFile(t, root, "notes.txt", []byte("notes"))
	base := startCaddyWebBackend(t, root)
	names := []string{"modern.avif", "notes.txt", "picture.png"}

	list := getListing(t, base+"/")
	require.Len(t, findNodes(list.doc, byTag("table")), 1)
	require.Empty(t, findNodes(list.doc, byTag("img")), "previews belong to the grid")
	require.Equal(t, names, list.names())

	grid := getListing(t, base+"/?layout=grid")
	require.Empty(t, findNodes(grid.doc, byTag("table")))
	require.Len(t, findNodes(grid.doc, byClass("entry")), 3)
	require.Equal(t, names, grid.names())

	var previews []string
	for _, img := range findNodes(grid.doc, byTag("img")) {
		previews = append(previews, grid.resolve(t, attr(img, "src")))
	}
	require.Equal(t, []string{base + "/modern.avif", base + "/picture.png"}, previews)
	resp := browseGet(t, previews[1])
	require.Equal(t, "image/png", resp.header.Get("Content-Type"))
	require.Equal(t, picture, resp.body)

	t.Run("grid sort links", func(t *testing.T) {
		links := pageLinks(getListing(t, base+"/?layout=grid&sort=size&order=asc"), "main")
		for _, want := range []string{
			"?sort=name&order=asc&layout=grid",
			"?sort=size&order=desc&layout=grid",
			"?sort=time&order=asc&layout=grid",
		} {
			require.Contains(t, links, want)
		}
	})
}

// specialNames hold the characters that a listing has to escape differently in text, in an
// attribute and in a URL.
var specialNames = []string{
	"plain space.txt",
	"a:b.txt",
	"x&amp;y.txt",
	"日本語 ünïcode.txt",
	"hash#query?percent%41&amp;.txt",
	"colon:semi;plus+.txt",
	`quote"and'apostrophe.txt`,
	"<script>alert(1)<script>.txt",
	`"><img src=x onerror=alert(1)>.txt`,
	"{{.Name}}.txt",
}

func TestCaddyWebBackendEscapesNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows does not allow these file names")
	}
	root := t.TempDir()
	picture := pngBytes(t)
	for _, name := range specialNames {
		writeBrowseFile(t, root, name, []byte(name))
		writeBrowseFile(t, root, "dir "+name+"/inside.txt", []byte("inside "+name))
	}
	// each picture has its own content, so a preview that loads another file is noticed.
	pictures := map[string][]byte{}
	for _, name := range specialNames {
		name = strings.TrimSuffix(name, ".txt") + ".png"
		pictures[name] = append(bytes.Clone(picture), name...)
		writeBrowseFile(t, root, "pictures/"+name, pictures[name])
	}
	base := startCaddyWebBackend(t, root)

	for _, layout := range []string{"list", "grid"} {
		t.Run(layout, func(t *testing.T) {
			page := getListing(t, base+"/?layout="+layout)
			require.Empty(t, findNodes(page.doc, byTag("img")), "a file name must not become markup")
			for _, n := range findNodes(page.doc, byTag("script")) {
				require.NotContains(t, textOf(n), "alert(1)")
			}

			links := map[string]string{}
			for _, e := range page.entries() {
				links[e.name] = page.resolve(t, e.href)
			}
			for _, name := range specialNames {
				require.Contains(t, links, name)
				require.Equal(t, name, string(browseGet(t, links[name]).body))

				dir := "dir " + name + "/"
				require.Contains(t, links, dir)
				nested := getListing(t, links[dir])
				require.Equal(t, []string{"inside.txt"}, nested.names())
				require.Equal(t, "inside "+name, string(browseGet(t, nested.resolve(t, nested.entries()[0].href)).body))
				crumbs := findNodes(findNodes(nested.doc, byTag("h1"))[0], byTag("a"))
				require.Equal(t, "dir "+name, textOf(crumbs[len(crumbs)-1]))
				require.Equal(t, "dir "+name, textOf(findNodes(nested.doc, byTag("title"))[0]))
			}
		})
	}

	t.Run("preview", func(t *testing.T) {
		page := getListing(t, base+"/pictures/?layout=grid")
		entries := findNodes(page.doc, byClass("entry"))
		require.Len(t, entries, len(pictures))
		for _, entry := range entries {
			name := textOf(findNodes(entry, byClass("name"))[0])
			require.Contains(t, pictures, name)
			previews := findNodes(entry, byTag("img"))
			require.Len(t, previews, 1, name)
			target := page.resolve(t, attr(previews[0], "src"))
			require.True(t, strings.HasPrefix(target, base+"/pictures/"), "the preview of '%s' points at '%s'", name, target)
			resp := browseGet(t, target)
			require.Equal(t, http.StatusOK, resp.status, name)
			require.Equal(t, "image/png", resp.header.Get("Content-Type"), name)
			require.Equal(t, pictures[name], resp.body, name)
		}
	})
}

func TestCaddyWebBackendListsAsJSONAndText(t *testing.T) {
	root := t.TempDir()
	writeBrowseFile(t, root, "sub/inner.txt", []byte("inner"))
	writeBrowseFile(t, root, "a&b #1.txt", make([]byte, 2048))
	base := startCaddyWebBackend(t, root)

	resp := browseGet(t, base+"/", "Accept", "application/json")
	require.Equal(t, http.StatusOK, resp.status)
	require.Equal(t, "application/json; charset=utf-8", resp.header.Get("Content-Type"))
	var items []struct {
		Name  string `json:"name"`
		Size  int64  `json:"size"`
		URL   string `json:"url"`
		IsDir bool   `json:"is_dir"`
	}
	require.NoError(t, json.Unmarshal(resp.body, &items))
	require.Len(t, items, 2)
	require.Equal(t, "sub/", items[0].Name)
	require.True(t, items[0].IsDir)
	require.Equal(t, "a&b #1.txt", items[1].Name)
	require.EqualValues(t, 2048, items[1].Size)
	require.Equal(t, "./a&b%20%231.txt", items[1].URL)
	require.False(t, items[1].IsDir)

	resp = browseGet(t, base+"/", "Accept", "text/plain")
	require.Equal(t, http.StatusOK, resp.status)
	require.Equal(t, "text/plain; charset=utf-8", resp.header.Get("Content-Type"))
	lines := strings.Split(strings.TrimSpace(string(resp.body)), "\n")
	require.Len(t, lines, 4)
	require.Equal(t, []string{"Name", "Size", "Modified"}, strings.Fields(lines[0]))
	require.Contains(t, lines[2], "sub/")
	require.Contains(t, lines[3], "a&b #1.txt")
	require.Contains(t, lines[3], "2.0 KiB")
	require.NotContains(t, string(resp.body), "<")
}

func TestDefaultListingContentSecurityPolicy(t *testing.T) {
	root := t.TempDir()
	writeBrowseFile(t, root, "picture.png", pngBytes(t))
	writeBrowseFile(t, root, "sub/notes.txt", []byte("notes"))

	forEachDefaultListing(t, root, func(t *testing.T, base string) {
		seen := map[string]bool{}
		for _, target := range []string{"/", "/", "/?layout=grid", "/sub/"} {
			page := getListing(t, base+target)

			policies := page.header.Values("Content-Security-Policy")
			require.Len(t, policies, 1)
			nonce := regexp.MustCompile(`script-src 'nonce-([^']+)'`).FindStringSubmatch(policies[0])
			require.NotNil(t, nonce, policies[0])
			require.GreaterOrEqual(t, len(nonce[1]), 32)
			require.False(t, seen[nonce[1]], "a nonce was used twice")
			seen[nonce[1]] = true
			require.Equal(t, fmt.Sprintf("default-src 'none'; img-src 'self'; object-src 'none'; base-uri 'none'; "+
				"script-src 'nonce-%[1]s'; style-src 'nonce-%[1]s'; frame-ancestors 'self'; form-action 'self';", nonce[1]), policies[0])

			scripts, styles := findNodes(page.doc, byTag("script")), findNodes(page.doc, byTag("style"))
			require.NotEmpty(t, scripts)
			require.NotEmpty(t, styles)
			for _, n := range append(scripts, styles...) {
				require.Equal(t, nonce[1], attr(n, "nonce"))
			}

			// the policy blocks style attributes, inline handlers and 'javascript:' links, so the page
			// must not carry any.
			for _, n := range findNodes(page.doc, func(*html.Node) bool { return true }) {
				for _, a := range n.Attr {
					require.NotEqual(t, "style", a.Key, "style attribute on <%s>", n.Data)
					require.False(t, strings.HasPrefix(a.Key, "on"), "inline handler %s on <%s>", a.Key, n.Data)
					require.False(t, strings.HasPrefix(a.Val, "javascript:"), "%s on <%s>", a.Val, n.Data)
				}
			}
		}
	})
}

func TestDefaultListingFooter(t *testing.T) {
	root := t.TempDir()
	writeBrowseFile(t, root, "notes.txt", []byte("notes"))

	forEachDefaultListing(t, root, func(t *testing.T, base string) {
		for _, layout := range []string{"list", "grid"} {
			page := getListing(t, base+"/?layout="+layout)
			footers := findNodes(page.doc, byTag("footer"))
			require.Len(t, footers, 1)
			require.Equal(t, "Served with — Powered by zrok", strings.Join(strings.Fields(textOf(footers[0])), " "))

			links := findNodes(footers[0], byTag("a"))
			require.Len(t, links, 2)
			for i, href := range []string{"https://caddyserver.com", "https://zrok.io"} {
				require.Equal(t, href, attr(links[i], "href"))
				require.Equal(t, "noopener noreferrer", attr(links[i], "rel"))
				require.Len(t, findNodes(links[i], byTag("svg")), 1)
			}

			// caddy's link holds only its logo, so it needs a label.
			require.Len(t, findNodes(links[0], byClass("caddy-logo")), 1)
			require.Empty(t, strings.TrimSpace(textOf(links[0])))
			require.Equal(t, "Caddy", attr(links[0], "aria-label"))

			// the text names the zrok link, so the artwork beside it is hidden from screen readers.
			require.Equal(t, "zrok", strings.TrimSpace(textOf(links[1])))
			rocket := findNodes(links[1], byTag("svg"))[0]
			require.Equal(t, "true", attr(rocket, "aria-hidden"))

			// the inlined outline and fill are the ones in the web console's artwork.
			purple, green := readRocket(t, "purple"), readRocket(t, "green")
			require.Equal(t, purple.ViewBox, attr(rocket, "viewBox"))
			require.Equal(t, purple.Group.Transform, attr(findNodes(rocket, byTag("g"))[0], "transform"))
			paths := findNodes(rocket, byTag("path"))
			require.Len(t, paths, 2)
			require.Len(t, purple.Group.Paths, 2)
			require.Len(t, green.Group.Paths, 1)
			require.Equal(t, purple.Group.Paths[0].D, attr(paths[0], "d"))
			require.Equal(t, purple.Group.Paths[1].D, attr(paths[1], "d"))
			require.Equal(t, green.Group.Paths[0].D, attr(paths[1], "d"))

			// both logos are inline: nothing in the footer loads a resource or carries a blocked style.
			for _, n := range findNodes(footers[0], func(n *html.Node) bool { return n.Data != "a" }) {
				for _, name := range []string{"src", "srcset", "href", "xlink:href"} {
					require.Empty(t, attr(n, name), "<%s> in the footer loads a resource", n.Data)
				}
				require.Empty(t, attr(n, "style"), "the content security policy blocks style attributes")
			}
		}
	})
}

type rocketArtwork struct {
	ViewBox string `xml:"viewBox,attr"`
	Group   struct {
		Transform string `xml:"transform,attr"`
		Paths     []struct {
			D string `xml:"d,attr"`
		} `xml:"path"`
	} `xml:"g"`
}

func readRocket(t *testing.T, color string) rocketArtwork {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "ui", "src", "assets", "zrok-1.0.0-rocket-"+color+".svg"))
	require.NoError(t, err)
	var art rocketArtwork
	require.NoError(t, xml.Unmarshal(raw, &art))
	return art
}

// zrokBlock matches one marked zrok addition to the listing template, markers included.
var zrokBlock = regexp.MustCompile(`(?ms)^[^\n]*zrok:begin.*?zrok:end[^\n]*\n`)

var (
	caddyLogo  = regexp.MustCompile(`(?s)<svg class="caddy-logo".*?</svg>`)
	styleValue = regexp.MustCompile(`style="([^"]*)"`)
)

// editCaddyTemplate makes zrok's three edits to caddy's own lines. each one has to find the text
// it replaces, so an edit that a caddy upgrade makes unnecessary or moves is reported.
func editCaddyTemplate(t *testing.T, template string) string {
	t.Helper()

	// the content security policy blocks the logo's style attributes, so their declarations
	// become svg presentation attributes: 'style="fill:red;"' is written 'fill="red"'.
	logos := caddyLogo.FindAllString(template, -1)
	require.Len(t, logos, 1)
	require.Regexp(t, styleValue, logos[0], "caddy's logo has no style attributes left to convert")
	converted := styleValue.ReplaceAllStringFunc(logos[0], func(style string) string {
		var attrs []string
		for _, declaration := range strings.Split(styleValue.FindStringSubmatch(style)[1], ";") {
			if property, value, ok := strings.Cut(declaration, ":"); ok {
				attrs = append(attrs, fmt.Sprintf("%s=%q", property, value))
			}
		}
		return strings.Join(attrs, " ")
	})
	template = strings.Replace(template, logos[0], converted, 1)

	for _, edit := range []struct{ caddy, zrok string }{
		// the logo is the link's only content, and has no text for a screen reader.
		{`href="https://caddyserver.com">`, `href="https://caddyserver.com" aria-label="Caddy">`},
		// caddy's preview address breaks on a name such as 'a:b.png' or 'x&amp;y.png'.
		{`src="{{.Name | pathEscape}}"`, `src="{{html .URL}}"`},
	} {
		require.Equal(t, 1, strings.Count(template, edit.caddy), "caddy's template no longer has '%s' once", edit.caddy)
		template = strings.Replace(template, edit.caddy, edit.zrok, 1)
	}
	return template
}

// TestBrowseTemplateMatchesCaddy fails when browse.html differs from the template of the caddy
// version in go.mod by anything but the marked zrok blocks and the edits in editCaddyTemplate.
// after a caddy upgrade that changes the template, copy the new one over browse.html, repeat the
// edits and put the blocks back.
func TestBrowseTemplateMatchesCaddy(t *testing.T) {
	require.Equal(t, browseHtml, fileserver.BrowseTemplate, "zrok's template is the process-wide default")
	require.NotContains(t, upstreamBrowseTemplate, "zrok", "the upstream template was read after it was replaced")

	require.Len(t, zrokBlock.FindAllString(browseHtml, -1), 3)
	stripped, expected := zrokBlock.ReplaceAllString(browseHtml, ""), editCaddyTemplate(t, upstreamBrowseTemplate)
	if stripped != expected {
		ours, theirs := strings.Split(stripped, "\n"), strings.Split(expected, "\n")
		for i := range min(len(ours), len(theirs)) {
			require.Equal(t, theirs[i], ours[i], "first difference from caddy's edited template, at its line %d", i+1)
		}
		t.Fatalf("browse.html has %d lines outside the zrok blocks, caddy's template has %d", len(ours), len(theirs))
	}
}

func TestCaddyfileBackendCustomBrowseTemplate(t *testing.T) {
	root := t.TempDir()
	writeBrowseFile(t, root, "sub/notes.txt", []byte("notes"))
	custom := filepath.Join(t.TempDir(), "listing.html")
	require.NoError(t, os.WriteFile(custom, []byte(`custom {{.Path}}:{{range .Items}} {{.Name}}{{end}}`), 0600))
	base, _ := startCaddyfileBackend(t, "", fmt.Sprintf("\troot * %s\n\tfile_server {\n\t\tbrowse %s\n\t}\n", root, custom))

	for target, body := range map[string]string{"/": "custom /: sub/", "/sub/": "custom /sub: notes.txt"} {
		resp := browseGet(t, base+target)
		require.Equal(t, http.StatusOK, resp.status)
		require.Equal(t, body, string(resp.body))
		require.Empty(t, resp.header.Get("Content-Security-Policy"), "the default listing's policy must not reach a custom one")
	}
}

func TestCaddyfileBackendHidesFilesFromListings(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"", "sub/", "sub/deeper/"} {
		writeBrowseFile(t, root, dir+"public.txt", []byte("public"))
		writeBrowseFile(t, root, dir+".env", []byte("secret"))
		writeBrowseFile(t, root, dir+"private/key.txt", []byte("secret"))
	}
	base, _ := startCaddyfileBackend(t, "", fmt.Sprintf("\troot * %s\n\tfile_server browse {\n\t\thide .env private\n\t}\n", root))

	for target, names := range map[string][]string{
		"/":            {"sub/", "public.txt"},
		"/sub/":        {"deeper/", "public.txt"},
		"/sub/deeper/": {"public.txt"},
	} {
		require.Equal(t, names, getListing(t, base+target).names(), target)
		for _, accept := range []string{"application/json", "text/plain"} {
			body := string(browseGet(t, base+target, "Accept", accept).body)
			require.Contains(t, body, "public.txt")
			require.NotContains(t, body, ".env")
			require.NotContains(t, body, "private")
		}
		for _, hidden := range []string{".env", "private/", "private/key.txt"} {
			require.Equal(t, http.StatusNotFound, browseGet(t, base+target+hidden).status, target+hidden)
		}
	}
}

// TestCaddyfileBackendHidesFilesByPath covers 'hide' with a path: the file is left out of the
// listing as well as refused. caddy v2.11.7 refused it and still listed its name.
func TestCaddyfileBackendHidesFilesByPath(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"", "docs/", "with space/"} {
		writeBrowseFile(t, root, dir+"public.txt", []byte("public"))
		writeBrowseFile(t, root, dir+"draft.txt", []byte("secret"))
	}
	base, _ := startCaddyfileBackend(t, "", fmt.Sprintf("\troot * %[1]s\n\tfile_server browse {\n\t\thide %[1]s/docs/draft.txt \"%[1]s/with space/draft.txt\"\n\t}\n", root))

	require.Contains(t, getListing(t, base+"/").names(), "draft.txt")
	for _, dir := range []string{"/docs/", "/with%20space/"} {
		require.Equal(t, []string{"public.txt"}, getListing(t, base+dir).names(), dir)
		require.NotContains(t, string(browseGet(t, base+dir, "Accept", "application/json").body), "draft.txt")
		require.Equal(t, http.StatusNotFound, browseGet(t, base+dir+"draft.txt").status, dir)
	}
}

// TestListingFollowsDirectoryLinks covers a symbolic link to a directory, in a directory whose
// name is escaped in the address: it is listed as a directory and opens.
func TestListingFollowsDirectoryLinks(t *testing.T) {
	root := t.TempDir()
	writeBrowseFile(t, root, "photos/beach.txt", []byte("beach"))
	require.NoError(t, os.Mkdir(filepath.Join(root, "with space"), 0700))
	if err := os.Symlink(filepath.Join("..", "photos"), filepath.Join(root, "with space", "album")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}

	forEachDefaultListing(t, root, func(t *testing.T, base string) {
		page := getListing(t, base+"/with%20space/")
		require.Equal(t, []string{"album/"}, page.names())
		require.Equal(t, []string{"beach.txt"}, getListing(t, page.resolve(t, page.entries()[0].href)).names())
	})
}
