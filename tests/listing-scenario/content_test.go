//go:build linux

package listingscenario

// the synthetic content a share lists: a few files of different sizes, two directories, one of them nested, a binary
// payload to download, and pictures whose names are the special cases of stage 4d.1's preview fix, among them a
// colon, an escaped ampersand, URL delimiters, a space and non-ASCII letters. every picture is random noise with
// dimensions of its own, so a preview shows which picture it is by its size, and its bytes by their digest.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

type picture struct {
	width, height int
}

type item struct {
	data    []byte
	picture *picture
}

// content is one share's tree: every file by its slash-separated path from the root
type content struct {
	dir     string
	payload string
	files   map[string]item
}

// rootPictures are the pictures at the root, in the order their dimensions are assigned
var rootPictures = []string{"sunset.png", "a:b.png", "x&amp;y.png", "photo #1 50%.png", "ünï café.png"}

func newContent(t *testing.T, dir, run string) *content {
	t.Helper()
	c := &content{dir: dir, payload: "payload-" + run + ".bin", files: map[string]item{}}
	payload := randomBytes(t, 300<<10)
	payload[0] = 0 // binary from the first byte, so that no server takes it for text
	c.add(t, c.payload, item{data: payload})
	c.add(t, "README.txt", item{data: []byte(strings.Repeat("synthetic listing content\n", 40))})
	c.add(t, "notes.md", item{data: []byte(strings.Repeat("# notes\n", 400))})
	c.add(t, "docs/guide-1.md", item{data: []byte(strings.Repeat("guide one\n", 100))})
	c.add(t, "docs/guide-2.md", item{data: []byte(strings.Repeat("guide two\n", 500))})
	c.add(t, "docs/api/reference.md", item{data: []byte("reference\n")})
	n := 0
	for _, name := range append(slices.Clone(rootPictures), "photos/beach.png", "photos/night.png") {
		p := &picture{width: 40 + 9*n, height: 30 + 7*n}
		c.add(t, name, item{data: noise(t, p), picture: p})
		n++
	}
	return c
}

func (c *content) add(t *testing.T, name string, it item) {
	t.Helper()
	path := filepath.Join(c.dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, it.data, 0o644); err != nil {
		t.Fatal(err)
	}
	c.files[name] = it
}

// listed returns the names a listing of dir ("" for the root) shows, directories with a trailing slash
func (c *content) listed(dir string) []string {
	prefix := ""
	if dir != "" {
		prefix = strings.TrimSuffix(dir, "/") + "/"
	}
	seen := map[string]bool{}
	for path := range c.files {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		rest := strings.TrimPrefix(path, prefix)
		if i := strings.Index(rest, "/"); i >= 0 {
			seen[rest[:i+1]] = true
		} else {
			seen[rest] = true
		}
	}
	var out []string
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// pictures returns the pictures directly in dir, by name
func (c *content) pictures(dir string) map[string]item {
	out := map[string]item{}
	prefix := ""
	if dir != "" {
		prefix = strings.TrimSuffix(dir, "/") + "/"
	}
	for path, it := range c.files {
		rest, found := strings.CutPrefix(path, prefix)
		if found && it.picture != nil && !strings.Contains(rest, "/") {
			out[rest] = it
		}
	}
	return out
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func noise(t *testing.T, p *picture) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, p.width, p.height))
	px := randomBytes(t, p.width*p.height*3)
	for i := 0; i < p.width*p.height; i++ {
		img.Set(i%p.width, i/p.width, color.RGBA{R: px[3*i], G: px[3*i+1], B: px[3*i+2], A: 255})
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
