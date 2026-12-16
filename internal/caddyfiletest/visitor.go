package caddyfiletest

import (
	"context"
	"crypto/tls"
	"errors"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Visitor is a browser with its own cookies and connections. it does not follow redirects by itself. its cookie jar
// keeps 'Secure' and host-only cookies as a browser does, and ignores 'SameSite'.
type Visitor struct {
	*http.Client
	share *Share
	// Header is sent with every request to the share, as a hostile or misconfigured client would.
	Header http.Header
}

func (s *Share) Visitor(t testing.TB) *Visitor {
	t.Helper()
	return s.VisitorFrom(t, DefaultVisitor)
}

// VisitorFrom is a Visitor whose connections come from the IP address addr.
func (s *Share) VisitorFrom(t testing.TB, addr string) *Visitor {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	dialer := &net.Dialer{}
	return &Visitor{share: s, Header: http.Header{}, Client: &http.Client{
		Jar:           jar,
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
				switch target {
				case Host + ":443":
					conn, err := dialer.DialContext(ctx, network, s.front)
					if err == nil {
						s.visitors.Store(conn.LocalAddr().String(), addr)
					}
					return conn, err
				case Host + ":80":
					if s.plain == "" {
						return nil, errors.New("the share has no http listener")
					}
					return dialer.DialContext(ctx, network, s.plain)
				}
				return dialer.DialContext(ctx, network, target)
			},
		},
	}}
}

// Response is a response whose body has been read.
type Response struct {
	*http.Response
	Text string
}

// Link returns the address of the page's link that starts with prefix.
func (r *Response) Link(t testing.TB, prefix string) string {
	t.Helper()
	for _, match := range linkPattern.FindAllStringSubmatch(r.Text, -1) {
		target, err := r.Request.URL.Parse(html.UnescapeString(match[1]))
		require.NoError(t, err)
		if strings.HasPrefix(target.String(), prefix) {
			return target.String()
		}
	}
	require.Fail(t, "no such link", "'%s' in %s", prefix, r.Request.URL)
	return ""
}

func (v *Visitor) Send(t testing.TB, req *http.Request) *Response {
	t.Helper()
	if req.URL.Host == Host {
		for name, values := range v.Header {
			req.Header[name] = values
		}
	}
	resp, err := v.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	if v.share.plain == "" {
		requireNoPlainAddress(t, req, resp.Header, string(body))
	}
	return &Response{resp, string(body)}
}

// requireNoPlainAddress fails when a response sends the visitor to the share over http: in a header, such as a
// 'Location' or an address nested in its query, or in the page, such as a form's action.
func requireNoPlainAddress(t testing.TB, req *http.Request, header http.Header, body string) {
	t.Helper()
	parts := []string{body}
	for _, values := range header {
		parts = append(parts, values...)
	}
	for _, part := range parts {
		for range 3 {
			require.NotContains(t, part, "http://"+Host, "%s %s", req.Method, req.URL)
			part = strings.NewReplacer("%25", "%", "%3A", ":", "%3a", ":", "%2F", "/", "%2f", "/", `\/`, "/", "&#x2F;", "/").Replace(part)
		}
	}
}

func (v *Visitor) Open(t testing.TB, target string) *Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	require.NoError(t, err)
	return v.Send(t, req)
}

func (v *Visitor) Submit(t testing.TB, target string, form url.Values) *Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return v.Send(t, req)
}

// Follow follows redirects and returns the last response and each address it was sent to.
func (v *Visitor) Follow(t testing.TB, resp *Response) (*Response, []string) {
	t.Helper()
	var hops []string
	for resp.StatusCode >= 300 && resp.StatusCode < 400 {
		require.Less(t, len(hops), 10, "redirect loop: %v", hops)
		next, err := resp.Location()
		require.NoError(t, err)
		hops = append(hops, next.String())
		resp = v.Open(t, next.String())
	}
	return resp, hops
}

// SetCookie puts a cookie in the visitor's jar as if target had set it.
func (v *Visitor) SetCookie(target string, c *http.Cookie) {
	u, _ := url.Parse(target)
	v.Jar.SetCookies(u, []*http.Cookie{c})
}

// SignedInAs returns the email the protected route sees, or "" when it sends the visitor to sign in.
func (v *Visitor) SignedInAs(t testing.TB) string {
	t.Helper()
	resp := v.Open(t, Base+"/private")
	if resp.StatusCode == http.StatusFound {
		require.Contains(t, resp.Header.Get("Location"), "/auth")
		return ""
	}
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return resp.Text
}

var (
	linkPattern       = regexp.MustCompile(`<a[^>]+href="([^"]+)"`)
	formActionPattern = regexp.MustCompile(`action="([^"]+)"`)
	formInputPattern  = regexp.MustCompile(`<input[^>]+>`)
	inputNamePattern  = regexp.MustCompile(`name="([^"]+)"`)
	inputValuePattern = regexp.MustCompile(`value="([^"]*)"`)
)

// SubmitPassword answers the portal's user name and password forms.
func (v *Visitor) SubmitPassword(t testing.TB, user, password string) *Response {
	t.Helper()
	page, _ := v.Follow(t, v.Submit(t, Base+"/auth/login", url.Values{"username": {user}, "realm": {"local"}}))
	action := formActionPattern.FindStringSubmatch(page.Text)
	if action == nil {
		return page
	}
	form := url.Values{}
	for _, input := range formInputPattern.FindAllString(page.Text, -1) {
		name, value := inputNamePattern.FindStringSubmatch(input), inputValuePattern.FindStringSubmatch(input)
		if name != nil && value != nil {
			form.Set(name[1], value[1])
		}
	}
	form.Set("secret", password)
	target, err := page.Request.URL.Parse(action[1])
	require.NoError(t, err)
	return v.Submit(t, target.String(), form)
}

func FindCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}
