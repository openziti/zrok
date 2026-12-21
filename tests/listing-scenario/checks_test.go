//go:build linux

package listingscenario

// the browser checks of a directory listing. each returns what it found wrong, or nothing, and on success a line of
// evidence for the report. a check never stops at the first problem it finds unless the page cannot be used at all,
// so a failure says everything that is wrong with the page. every check runs in its own page, a browser context of
// its own, against a site: one share's listing as the browser reaches it, over HTTPS through the test's front.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openziti/zrok/v2/tests/browser"
)

// site is one share's listing as the browser reaches it
type site struct {
	backend   string
	host      string
	front     *browser.Front
	content   *content
	authority string
}

func (s *site) url(path string) string { return s.front.URL(s.host, path) }

func (s *site) origin() string { return strings.TrimSuffix(s.url("/"), "/") }

type viewport struct {
	name          string
	width, height int
	mobile        bool
}

var (
	desktop = viewport{"desktop", 1280, 900, false}
	narrow  = viewport{"narrow", 390, 844, true}
)

// view is one way of looking at the root listing
type view struct {
	viewport
	scheme, layout string
}

func (v view) name() string { return v.viewport.name + " " + v.scheme + " " + v.layout }

// views covers both viewports, both color schemes and both layouts, each at least twice, without every combination
var views = []view{
	{desktop, "light", "list"},
	{desktop, "dark", "grid"},
	{narrow, "light", "grid"},
	{narrow, "dark", "list"},
}

// interactions are run at both viewports, in the light scheme
var interactions = []string{"layouts", "navigation and breadcrumbs", "sorting", "filtering", "download"}

// branding is what the footer's marks must compute to in each scheme: the rocket's fill and outline, and the
// wordmark's color. light uses the purple rocket of the login screen, dark the green one of the navigation bar.
var branding = map[string][3]string{
	"light": {"rgb(155, 243, 22)", "rgb(36, 23, 116)", "rgb(36, 23, 116)"},
	"dark":  {"none", "rgb(155, 243, 22)", "rgb(238, 238, 238)"},
}

type problems []string

func (p *problems) add(format string, args ...any) { *p = append(*p, fmt.Sprintf(format, args...)) }

func quoted(s []string) string { return "'" + strings.Join(s, "', '") + "'" }

func js(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// open opens a page at the viewport and scheme
func open(b *browser.Browser, vp viewport, scheme string) (*browser.Page, error) {
	pg, err := b.NewPage()
	if err != nil {
		return nil, err
	}
	if err := pg.Viewport(vp.width, vp.height, vp.mobile); err != nil {
		_ = pg.Close()
		return nil, err
	}
	if err := pg.ColorScheme(scheme); err != nil {
		_ = pg.Close()
		return nil, err
	}
	return pg, nil
}

type pageState struct {
	Href     string   `json:"href"`
	Protocol string   `json:"protocol"`
	Host     string   `json:"host"`
	Path     string   `json:"path"`
	Search   string   `json:"search"`
	Names    []string `json:"names"`
	Grid     bool     `json:"grid"`
	Table    bool     `json:"table"`
	Crumbs   []string `json:"crumbs"`
}

func state(pg *browser.Page) (*pageState, error) {
	var s pageState
	err := pg.Evaluate(`({href: location.href, protocol: location.protocol, host: location.host, path: decodeURIComponent(location.pathname),
		search: location.search, grid: !!document.querySelector('.listing.grid'), table: !!document.querySelector('.listing table'),
		names: [...document.querySelectorAll('.listing.grid .entry .name, .listing tr.file .name')].map((e) => e.textContent.trim()),
		crumbs: [...document.querySelectorAll('header h1 a')].map((a) => a.textContent.trim())})`, &s)
	return &s, err
}

func sameNames(got, want []string) bool {
	g, w := slices.Clone(got), slices.Clone(want)
	sort.Strings(g)
	sort.Strings(w)
	return slices.Equal(g, w)
}

// checkView loads the root listing in a view and checks that it arrived over HTTPS with the authority's certificate
// for the share's host, lists the share's content in the view's layout, renders both brands in the view's scheme,
// renders every picture's preview in the grid, and requested nothing it did not need
func checkView(b *browser.Browser, s *site, v view) (problems, string) {
	var p problems
	pg, err := open(b, v.viewport, v.scheme)
	if err != nil {
		p.add("opening a page: %v", err)
		return p, ""
	}
	defer func() { _ = pg.Close() }()
	path := "/"
	if v.layout == "grid" {
		path = "/?layout=grid"
	}
	if err := pg.Navigate(s.url(path)); err != nil {
		p.add("'%v' did not load: %v", s.url(path), err)
		return p, ""
	}
	st, err := state(pg)
	if err != nil {
		p.add("reading the page: %v", err)
		return p, ""
	}
	if st.Protocol != "https:" || st.Host != net.JoinHostPort(s.host, s.front.Port()) {
		p.add("the page is at '%v', not on '%v' over https", st.Href, s.host)
	}
	tls := ""
	for _, r := range pg.Records().Requests {
		if r.URL == s.url(path) && r.Type == "Document" {
			tls = fmt.Sprintf("%v, issued by '%v' for '%v'", r.Protocol, r.Issuer, r.Subject)
			if r.Status != 200 || !strings.HasPrefix(r.Protocol, "TLS") || r.Issuer != s.authority || r.Subject != s.host {
				p.add("the listing arrived with HTTP %d over '%v', issued by '%v' for '%v', not over TLS from the authority '%v' for '%v'",
					r.Status, r.Protocol, r.Issuer, r.Subject, s.authority, s.host)
			}
		}
	}
	if tls == "" {
		p.add("the page recorded no document response for '%v'", s.url(path))
	}
	if want := s.content.listed(""); !sameNames(st.Names, want) {
		p.add("the listing shows %v, not the share's %v", quoted(st.Names), quoted(want))
	}
	if (v.layout == "grid") != st.Grid || (v.layout == "list") != st.Table {
		p.add("the page is not in the '%v' layout (grid: %v, table: %v)", v.layout, st.Grid, st.Table)
	}
	p = append(p, checkBranding(pg, v)...)
	expected := map[string]bool{s.url(path): true}
	previews := ""
	if v.layout == "grid" {
		var pp problems
		var srcs []string
		pp, previews, srcs = checkPreviews(pg, s, "")
		p = append(p, pp...)
		// the previews' own addresses, as the browser requested them; checkPreviews judges what they delivered
		for _, src := range srcs {
			expected[src] = true
		}
	}
	p = append(p, checkQuiet(pg, s, expected)...)
	if len(p) > 0 {
		return p, ""
	}
	line := fmt.Sprintf("'%v' at %dx%d: %v; %d entries as shared; the zrok rocket, wordmark and Caddy mark rendered in the %v colors; no request beyond the listing",
		s.url(path), v.width, v.height, tls, len(st.Names), v.scheme)
	if previews != "" {
		line += "; " + previews
	}
	return nil, line
}

type mark struct {
	Present bool    `json:"present"`
	Visible bool    `json:"visible"`
	Left    float64 `json:"left"`
	Right   float64 `json:"right"`
}

// checkBranding checks the footer: the zrok link to https://zrok.io named "zrok", with the rocket and the wordmark
// rendered in the scheme's colors, beside Caddy's own linked mark, and every mark within the viewport's width
func checkBranding(pg *browser.Page, v view) problems {
	var p problems
	var f struct {
		Link     bool   `json:"link"`
		Name     string `json:"name"`
		Paths    int    `json:"paths"`
		Rocket   mark   `json:"rocket"`
		Wordmark mark   `json:"wordmark"`
		Caddy    mark   `json:"caddy"`
		Label    string `json:"label"`
		Fill     string `json:"fill"`
		Outline  string `json:"outline"`
		Color    string `json:"color"`
		Width    float64
	}
	err := pg.Evaluate(`(() => {
		const box = (e) => { if (!e) return {present: false}; const r = e.getBoundingClientRect(); const cs = getComputedStyle(e);
			return {present: true, visible: cs.display !== 'none' && cs.visibility !== 'hidden' && Number(cs.opacity) > 0 && r.width > 0 && r.height > 0,
				left: r.left, right: r.right}; };
		const footer = document.querySelector('footer');
		const link = footer?.querySelector('a[href="https://zrok.io"]');
		const rocket = link?.querySelector('svg.zrok-rocket');
		const word = link?.querySelector('.zrok-wordmark');
		const caddy = footer?.querySelector('a[href="https://caddyserver.com"]');
		const fill = rocket?.querySelector('.zrok-rocket-fill'), outline = rocket?.querySelector('.zrok-rocket-outline');
		return {link: !!link, name: link ? link.textContent.trim() : '', paths: rocket ? rocket.querySelectorAll('path').length : 0,
			rocket: box(rocket), wordmark: box(word), caddy: box(caddy?.querySelector('svg.caddy-logo')), label: caddy?.getAttribute('aria-label') ?? '',
			fill: fill ? getComputedStyle(fill).fill : '', outline: outline ? getComputedStyle(outline).fill : '', color: word ? getComputedStyle(word).color : '',
			width: document.documentElement.clientWidth};
	})()`, &f)
	if err != nil {
		p.add("reading the footer: %v", err)
		return p
	}
	if !f.Link || f.Name != "zrok" {
		p.add("the footer has no link to 'https://zrok.io' named 'zrok' (found: %v, named '%v')", f.Link, f.Name)
	}
	if !f.Rocket.Present || f.Paths != 2 {
		p.add("the footer has no zrok rocket of two paths (found: %v, %d paths)", f.Rocket.Present, f.Paths)
	}
	want := branding[v.scheme]
	if got := [3]string{f.Fill, f.Outline, f.Color}; got != want {
		p.add("in the '%v' scheme the rocket's fill, outline and wordmark are %v, not %v", v.scheme, quoted(got[:]), quoted(want[:]))
	}
	for _, m := range []struct {
		name string
		mark
	}{{"the zrok rocket", f.Rocket}, {"the zrok wordmark", f.Wordmark}, {"Caddy's mark", f.Caddy}} {
		switch {
		case !m.Present:
			p.add("%v is missing", m.name)
		case !m.Visible:
			p.add("%v is not rendered", m.name)
		case m.Left < 0 || m.Right > f.Width+0.5:
			p.add("%v lies outside the %v px viewport, at %.1f to %.1f", m.name, f.Width, m.Left, m.Right)
		}
	}
	if f.Label != "Caddy" {
		p.add("Caddy's link is named '%v', not 'Caddy'", f.Label)
	}
	return p
}

// checkPreviews checks every picture of dir in the grid: its preview has loaded, has the picture's own dimensions,
// and was delivered as the picture's exact bytes. it returns the addresses the grid shows the pictures' previews at.
func checkPreviews(pg *browser.Page, s *site, dir string) (problems, string, []string) {
	var p problems
	var shown map[string]struct {
		Src      string `json:"src"`
		Complete bool   `json:"complete"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
	}
	// previews load lazily, so each is scrolled into view and given time to load
	err := pg.Evaluate(`(async () => { const out = {};
		for (const e of document.querySelectorAll('.listing.grid .entry')) {
			const img = e.querySelector('img'); if (!img) continue;
			img.scrollIntoView({block: 'center'});
			for (let i = 0; i < 200 && !(img.complete && img.currentSrc); i++) await new Promise((r) => setTimeout(r, 50));
			out[e.querySelector('.name').textContent.trim()] = {src: img.currentSrc, complete: img.complete, width: img.naturalWidth, height: img.naturalHeight};
		}
		return out; })()`, &shown)
	if err != nil {
		p.add("reading the previews: %v", err)
		return p, "", nil
	}
	pictures := s.content.pictures(dir)
	var names []string
	for name := range pictures {
		names = append(names, name)
	}
	sort.Strings(names)
	var srcs []string
	for _, name := range names {
		want := pictures[name]
		got, found := shown[name]
		if found && got.Src != "" {
			srcs = append(srcs, got.Src)
		}
		switch {
		case !found:
			p.add("the grid shows no preview of '%v'", name)
			continue
		case !got.Complete || got.Width == 0:
			p.add("the preview of '%v' did not load", name)
			continue
		case got.Width != want.picture.width || got.Height != want.picture.height:
			p.add("the preview of '%v' is %dx%d, not the picture's %dx%d", name, got.Width, got.Height, want.picture.width, want.picture.height)
		}
		body, err := pg.ResponseBody(got.Src)
		if err != nil {
			p.add("the preview of '%v': %v", name, err)
		} else if digest(body) != digest(want.data) {
			p.add("the preview of '%v' was delivered as other bytes than the picture's", name)
		}
	}
	if len(p) > 0 {
		return p, "", srcs
	}
	return nil, fmt.Sprintf("%d previews, %v, each of its picture's dimensions and bytes", len(names), quoted(names)), srcs
}

// checkQuiet checks that the page requested only its own origin, and only the expected URLs when given, raised no
// content security policy violation, threw nothing, and logged nothing but the 404 for the browser's own favicon
// request
func checkQuiet(pg *browser.Page, s *site, expected map[string]bool) problems {
	var p problems
	r := pg.Records()
	favicon := s.url("/favicon.ico")
	for _, req := range r.Requests {
		switch {
		case req.URL == favicon:
		case !strings.HasPrefix(req.URL, s.origin()+"/"):
			p.add("the page requested '%v', outside the share", req.URL)
		case expected != nil && !expected[req.URL]:
			p.add("the page requested '%v', which the listing does not need", req.URL)
		}
	}
	for _, v := range r.Violations {
		p.add("a content security policy violation: '%v' blocked '%v'", v.Directive, v.Blocked)
	}
	for _, e := range r.Exceptions {
		p.add("the page threw: %v", e)
	}
	for _, m := range r.Console {
		switch {
		case m.URL == favicon && m.Source == "network":
		case m.Source == "security" && strings.Contains(m.Text, "Content Security Policy"):
			p.add("the browser logged a content security policy violation: %v", m.Text)
		default:
			p.add("the page logged (%v, %v): %v", m.Source, m.Level, m.Text)
		}
	}
	for _, f := range r.Failures {
		p.add("%v", f)
	}
	return p
}

// target marks the listing's link to name, so that it can be clicked by a selector
func target(pg *browser.Page, name string) error {
	var found bool
	if err := pg.Evaluate(fmt.Sprintf(`(() => { const a = [...document.querySelectorAll('.listing a')].find((a) => a.querySelector('.name')?.textContent.trim() === %s);
		if (a) a.dataset.scenarioTarget = 'yes'; return !!a; })()`, js(name)), &found); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("the listing has no link to '%v'", name)
	}
	return nil
}

const targeted = `[data-scenario-target="yes"]`

// checkInteraction runs one of the interactions at the viewport
func checkInteraction(b *browser.Browser, s *site, vp viewport, which string) (problems, string) {
	var p problems
	pg, err := open(b, vp, "light")
	if err != nil {
		p.add("opening a page: %v", err)
		return p, ""
	}
	defer func() { _ = pg.Close() }()
	if err := pg.Navigate(s.url("/")); err != nil {
		p.add("'%v' did not load: %v", s.url("/"), err)
		return p, ""
	}
	var line string
	switch which {
	case "layouts":
		p, line = layouts(pg, s)
	case "navigation and breadcrumbs":
		p, line = navigation(pg, s)
	case "sorting":
		p, line = sorting(pg, s)
	case "filtering":
		p, line = filtering(pg, s)
	case "download":
		p, line = download(pg, s)
	default:
		p.add("no interaction '%v'", which)
	}
	p = append(p, checkQuiet(pg, s, nil)...)
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("at %dx%d, %v", vp.width, vp.height, line)
}

// layouts switches to the grid and back with the listing's own controls
func layouts(pg *browser.Page, s *site) (problems, string) {
	var p problems
	want := s.content.listed("")
	for _, step := range []struct{ control, layout string }{{"#layout-grid", "grid"}, {"#layout-list", "list"}} {
		if err := pg.ClickAndWait(step.control); err != nil {
			p.add("switching to the '%v' layout: %v", step.layout, err)
			return p, ""
		}
		st, err := state(pg)
		if err != nil {
			p.add("reading the page: %v", err)
			return p, ""
		}
		inQuery := strings.Contains(st.Search, "layout=grid")
		if (step.layout == "grid") != (st.Grid && inQuery) || (step.layout == "list") != (st.Table && !inQuery) || !sameNames(st.Names, want) {
			p.add("after switching to '%v' the page is at '%v' (grid: %v, table: %v) and shows %v", step.layout, st.Search, st.Grid, st.Table, quoted(st.Names))
		}
	}
	return p, "the grid and list controls switched the layout, each showing the share's entries"
}

// navigation goes down two levels by the listing's links and back by the breadcrumbs
func navigation(pg *browser.Page, s *site) (problems, string) {
	var p problems
	steps := []struct {
		how, name, path, dir string
		crumb                bool
	}{
		{"the link", "docs/", "/docs/", "docs", false},
		{"the link", "api/", "/docs/api/", "docs/api", false},
		{"the breadcrumb", "docs", "/docs/", "docs", true},
		{"the breadcrumb", "", "/", "", true},
	}
	var crumbs []string
	for _, step := range steps {
		var err error
		if step.crumb {
			err = crumb(pg, step.name)
		} else {
			err = target(pg, step.name)
		}
		if err == nil {
			err = pg.ClickAndWait(targeted)
		}
		if err != nil {
			p.add("following %v '%v': %v", step.how, step.name, err)
			return p, ""
		}
		st, err := state(pg)
		if err != nil {
			p.add("reading the page: %v", err)
			return p, ""
		}
		if st.Path != step.path || !sameNames(st.Names, s.content.listed(step.dir)) {
			p.add("following %v '%v' led to '%v' showing %v, not to '%v' showing %v", step.how, step.name, st.Path, quoted(st.Names),
				step.path, quoted(s.content.listed(step.dir)))
		}
		if step.path == "/docs/api/" {
			crumbs = st.Crumbs
		}
	}
	if n := len(crumbs); n < 2 || crumbs[n-2] != "docs" || crumbs[n-1] != "api" {
		p.add("at '/docs/api/' the breadcrumbs are %v, not ending 'docs', 'api'", quoted(crumbs))
	}
	return p, fmt.Sprintf("links led to '/docs/' and '/docs/api/' (breadcrumbs %v), and the breadcrumbs back to '/docs/' and '/', each listing its directory", quoted(crumbs))
}

// crumb marks the breadcrumb named name, or the first one, the root, when name is empty
func crumb(pg *browser.Page, name string) error {
	var found bool
	if err := pg.Evaluate(fmt.Sprintf(`(() => { const all = [...document.querySelectorAll('header h1 a')];
		const a = %s === '' ? all[0] : all.find((a) => a.textContent.trim() === %s); if (a) a.dataset.scenarioTarget = 'yes'; return !!a; })()`,
		js(name), js(name)), &found); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no breadcrumb '%v'", name)
	}
	return nil
}

// sorting sorts by size and by name, each both ways, with the column headers
func sorting(pg *browser.Page, s *site) (problems, string) {
	var p problems
	files := 0
	for _, name := range s.content.listed("") {
		if !strings.HasSuffix(name, "/") {
			files++
		}
	}
	var ascending []string
	for _, step := range []struct{ header, sort, order string }{
		{`thead a[href^="?sort=size&"]`, "size", "asc"},
		{`thead a[href^="?sort=size&"]`, "size", "desc"},
		{`thead a[href^="?sort=name&"]`, "name", "asc"},
		{`thead a[href^="?sort=name&"]`, "name", "desc"},
	} {
		if err := pg.ClickAndWait(step.header); err != nil {
			p.add("sorting by '%v' '%v': %v", step.sort, step.order, err)
			return p, ""
		}
		var got struct {
			Search string    `json:"search"`
			Names  []string  `json:"names"`
			Sizes  []float64 `json:"sizes"`
		}
		if err := pg.Evaluate(`({search: location.search, names: [...document.querySelectorAll('tr.file .name')].map((e) => e.textContent.trim()),
			sizes: [...document.querySelectorAll('tr.file td.size')].map((e) => Number(e.dataset.size))})`, &got); err != nil {
			p.add("reading the page: %v", err)
			return p, ""
		}
		q, _ := url.ParseQuery(strings.TrimPrefix(got.Search, "?"))
		if q.Get("sort") != step.sort || q.Get("order") != step.order {
			p.add("the header asked for '%v', not sort '%v' order '%v'", got.Search, step.sort, step.order)
		}
		switch step.sort {
		case "size":
			ordered := slices.IsSorted(got.Sizes)
			if step.order == "desc" {
				ordered = slices.IsSortedFunc(got.Sizes, func(a, b float64) int { return cmp.Compare(b, a) })
			}
			if len(got.Sizes) != files || !ordered {
				p.add("sorted by size '%v', the files' sizes are %v", step.order, got.Sizes)
			}
		case "name":
			if step.order == "asc" {
				ascending = got.Names
				lower := slices.Clone(got.Names)
				if !slices.IsSortedFunc(lower, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) }) || !sameNames(got.Names, s.content.listed("")) {
					p.add("sorted by name ascending, the listing is %v", quoted(got.Names))
				}
			} else {
				reversed := slices.Clone(ascending)
				slices.Reverse(reversed)
				if !slices.Equal(got.Names, reversed) {
					p.add("sorted by name descending, the listing is %v, not the reverse of ascending", quoted(got.Names))
				}
			}
		}
	}
	return p, "the size and name headers sorted the listing each way"
}

// filtering types into the listing's filter in '/docs/' and clears it again
func filtering(pg *browser.Page, s *site) (problems, string) {
	var p problems
	if err := pg.Navigate(s.url("/docs/")); err != nil {
		p.add("'/docs/' did not load: %v", err)
		return p, ""
	}
	visible := func() ([]string, error) {
		var names []string
		err := pg.Evaluate(`[...document.querySelectorAll('tr.file')].filter((r) => getComputedStyle(r).display !== 'none').map((r) => r.querySelector('.name').textContent.trim())`, &names)
		return names, err
	}
	const query = "guide-2"
	if err := pg.Click("#filter"); err != nil {
		p.add("focusing the filter: %v", err)
		return p, ""
	}
	if err := pg.Type(query); err != nil {
		p.add("typing into the filter: %v", err)
		return p, ""
	}
	names, err := visible()
	if err != nil || !slices.Equal(names, []string{"guide-2.md"}) {
		p.add("filtered by '%v', the listing shows %v (%v)", query, quoted(names), err)
	}
	if err := pg.Backspace(len(query)); err != nil {
		p.add("clearing the filter: %v", err)
		return p, ""
	}
	names, err = visible()
	if err != nil || !sameNames(names, s.content.listed("docs")) {
		p.add("with the filter cleared, the listing shows %v (%v)", quoted(names), err)
	}
	return p, fmt.Sprintf("the filter '%v' left 'guide-2.md' alone in '/docs/', and clearing it showed every entry again", query)
}

// download downloads the payload by its link and compares it with the original
func download(pg *browser.Page, s *site) (problems, string) {
	var p problems
	if err := target(pg, s.content.payload); err != nil {
		p.add("%v", err)
		return p, ""
	}
	data, err := pg.Download(targeted, 60*time.Second)
	if err != nil {
		p.add("downloading '%v': %v", s.content.payload, err)
		return p, ""
	}
	want := s.content.files[s.content.payload].data
	if digest(data) != digest(want) {
		p.add("the download of '%v' (%d bytes, sha256 '%v') differs from the original (%d bytes, sha256 '%v')",
			s.content.payload, len(data), digest(data), len(want), digest(want))
		return p, ""
	}
	return nil, fmt.Sprintf("the browser downloaded '%v', %d bytes identical to the original, sha256 '%v'", s.content.payload, len(data), digest(data))
}

// checkCertificate requires the browser to refuse a host that the front's certificate does not name, which shows
// that it verifies certificates rather than accepting the authority's for any name
func checkCertificate(b *browser.Browser, front *browser.Front, host string) (problems, string) {
	var p problems
	pg, err := open(b, desktop, "light")
	if err != nil {
		p.add("opening a page: %v", err)
		return p, ""
	}
	defer func() { _ = pg.Close() }()
	err = pg.Navigate(front.URL(host, "/"))
	if err == nil || !strings.Contains(err.Error(), "ERR_CERT_COMMON_NAME_INVALID") {
		p.add("'%v', for which the front presents another host's certificate, was not refused for its name: %v", front.URL(host, "/"), err)
		return p, ""
	}
	return nil, fmt.Sprintf("'%v', presented another host's certificate, was refused: %v", front.URL(host, "/"), err)
}
