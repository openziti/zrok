//go:build linux

package oidcscenario

// the scenario's browser: an HTTP client with a cookie jar of its own that follows redirects and submits forms as a
// browser does, and reaches only the scenario's own endpoints. a host it is sent to resolves to loopback at the port
// named, and only for the host and port pairs it was given; it refuses anything else rather than dial it. it records
// the redirects it follows. what it reports never carries a URL's query, a body or a cookie: a query holds codes and
// states, and its errors are rebuilt without the request's URL for that reason.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/html"
)

const maxRedirects = 10

type browser struct {
	client    *http.Client
	jar       *cookiejar.Jar
	following bool
	hops      []*url.URL
}

// page is where a request ended: the last response, and the redirects followed to reach it
type page struct {
	url         *url.URL
	status      int
	contentType string
	location    string
	body        []byte
	hops        []*url.URL
}

// newBrowser returns a browser that trusts roots for TLS and reaches only the given host:port pairs, each at
// loopback. its jar takes cookies for any parent domain, as a browser's would for a domain off the public suffix list.
func newBrowser(roots *x509.CertPool, allowed ...string) *browser {
	jar, _ := cookiejar.New(nil)
	reachable := map[string]bool{}
	for _, a := range allowed {
		reachable[strings.ToLower(a)] = true
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	b := &browser{jar: jar}
	b.client = &http.Client{
		Jar:     jar,
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if !reachable[strings.ToLower(addr)] {
					return nil, fmt.Errorf("the browser was sent to '%v', outside the scenario", addr)
				}
				_, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
			},
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if !b.following {
				return http.ErrUseLastResponse
			}
			if len(via) > maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			u := *req.URL
			b.hops = append(b.hops, &u)
			return nil
		},
	}
	return b
}

// visit requests target and follows its redirects
func (b *browser) visit(target string) (*page, error) {
	return b.do(http.MethodGet, target, nil, true)
}

// visitOnce requests target and does not follow a redirect
func (b *browser) visitOnce(target string) (*page, error) {
	return b.do(http.MethodGet, target, nil, false)
}

// submit fills in the page's one form, its hidden fields with the given fields added, sends it as the form says and
// follows the redirects
func (b *browser) submit(p *page, fields map[string]string) (*page, error) {
	action, method, values, err := readForm(p.body)
	if err != nil {
		return nil, fmt.Errorf("the page at '%v': %w", describe(p.url), err)
	}
	target, err := p.url.Parse(action)
	if err != nil {
		return nil, fmt.Errorf("the form at '%v' has an unusable action", describe(p.url))
	}
	for k, v := range fields {
		values.Set(k, v)
	}
	if method != http.MethodPost {
		return nil, fmt.Errorf("the form at '%v' is sent with '%v', not POST", describe(p.url), method)
	}
	return b.do(method, target.String(), strings.NewReader(values.Encode()), true)
}

func (b *browser) do(method, target string, body io.Reader, follow bool) (*page, error) {
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		return nil, fmt.Errorf("an unusable request to '%v'", describeString(target))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	b.following, b.hops = follow, nil
	resp, err := b.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			// a url.Error prints the URL, query and all; report where it failed without it
			where := describeString(target)
			if len(b.hops) > 0 {
				where = describe(b.hops[len(b.hops)-1])
			}
			return nil, fmt.Errorf("'%v %v' failed: %v", method, where, ue.Err)
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading '%v': %v", describe(resp.Request.URL), err)
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return &page{
		url:         resp.Request.URL,
		status:      resp.StatusCode,
		contentType: mediaType,
		location:    resp.Header.Get("Location"),
		body:        data,
		hops:        b.hops,
	}, nil
}

// hasCookie reports whether the browser would send a cookie of that name, or a stripe of it, to target
func (b *browser) hasCookie(target, name string) bool {
	u, err := url.Parse(target)
	if err != nil {
		return false
	}
	for _, c := range b.jar.Cookies(u) {
		if c.Name == name || strings.HasPrefix(c.Name, name+"_") {
			return true
		}
	}
	return false
}

// cookieValues returns the values of every cookie the browser would send to the targets, for redaction
func (b *browser) cookieValues(targets ...string) []string {
	var out []string
	for _, target := range targets {
		u, err := url.Parse(target)
		if err != nil {
			continue
		}
		for _, c := range b.jar.Cookies(u) {
			out = append(out, c.Value)
		}
	}
	return out
}

// readForm returns the action, method and hidden fields of the page's one form
func readForm(body []byte) (string, string, url.Values, error) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return "", "", nil, fmt.Errorf("does not parse as html")
	}
	var forms []*html.Node
	var find func(*html.Node)
	find = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "form" {
			forms = append(forms, n)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(doc)
	if len(forms) != 1 {
		return "", "", nil, fmt.Errorf("has %d forms, not one", len(forms))
	}
	values := url.Values{}
	var hidden func(*html.Node)
	hidden = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "input" && attr(n, "type") == "hidden" && attr(n, "name") != "" {
			values.Add(attr(n, "name"), attr(n, "value"))
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			hidden(c)
		}
	}
	hidden(forms[0])
	method := strings.ToUpper(attr(forms[0], "method"))
	if method == "" {
		method = http.MethodGet
	}
	return attr(forms[0], "action"), method, values, nil
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// describe returns the URL without its query, fragment or user information
func describe(u *url.URL) string {
	if u == nil {
		return "nowhere"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

func describeString(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return "an unparseable URL"
	}
	return describe(u)
}

// at reports whether u is at the address and path
func at(u *url.URL, address, path string) bool {
	return u != nil && strings.EqualFold(u.Host, address) && u.Path == path
}
