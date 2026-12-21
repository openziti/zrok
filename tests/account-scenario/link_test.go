package accountscenario

import (
	"bytes"
	"fmt"
	"html/template"
	"regexp"
	"strings"
	"testing"

	"github.com/openziti/zrok/v2/controller/emailUi"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var linkToken = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// deliveredLink returns the link a reader of the email would follow to the controller's endpoint: the href of its one
// anchor under the endpoint, which must be exactly the endpoint, the path and a token. errors never carry the href,
// which holds a credential
func deliveredLink(body, endpoint, path string) (link, token string, err error) {
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return "", "", fmt.Errorf("the email's html does not parse: %w", err)
	}
	var hrefs []string
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode || n.DataAtom != atom.A {
			continue
		}
		for _, a := range n.Attr {
			if a.Namespace == "" && a.Key == "href" && strings.HasPrefix(a.Val, endpoint) {
				hrefs = append(hrefs, a.Val)
			}
		}
	}
	if len(hrefs) != 1 {
		return "", "", fmt.Errorf("the email has %d links to '%v', not 1", len(hrefs), endpoint)
	}
	token, ok := strings.CutPrefix(hrefs[0], endpoint+path)
	if !ok || !linkToken.MatchString(token) {
		return "", "", fmt.Errorf("the email's link to '%v' is not '%v%v' followed by a token", endpoint, endpoint, path)
	}
	return hrefs[0], token, nil
}

const linkEndpoint = "http://127.0.0.1:18080"

// renderLinkEmail renders one of the controller's emails with its link set to url, as the controller's senders do
func renderLinkEmail(t *testing.T, filename, url string) string {
	t.Helper()
	tmpl, err := template.ParseFS(emailUi.FS, filename)
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]string{"EmailAddress": "scenario-1-mail@zrok.internal", "Version": "v2.0.0-test", "VerifyUrl": url, "Url": url}
	buf := new(bytes.Buffer)
	if err := tmpl.Execute(buf, data); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestDeliveredLinkReadsTheAnchor(t *testing.T) {
	const token = "Ab3dE6gH9jK2"
	for _, c := range []struct{ filename, path string }{{"verify.gohtml", "/register/"}, {"resetPassword.gohtml", "/resetPassword/"}} {
		t.Run(c.filename, func(t *testing.T) {
			url := linkEndpoint + c.path + token
			body := renderLinkEmail(t, c.filename, url)

			link, got, err := deliveredLink(body, linkEndpoint, c.path)
			if err != nil || link != url || got != token {
				t.Fatalf("read '%v', '%v', %v", link, got, err)
			}

			// the url outside an anchor's href is not a link
			attribute := `href="` + url + `"`
			if strings.Count(body, attribute) != 1 {
				t.Fatalf("the rendered email does not carry the link as '%v'", attribute)
			}
			_, _, err = deliveredLink(strings.Replace(body, attribute, `title="`+url+`"`, 1), linkEndpoint, c.path)
			requireRefusal(t, err, "a url in a title", token)

			// a longer url is not the expected one, though it starts with it
			_, _, err = deliveredLink(renderLinkEmail(t, c.filename, url+"/extra"), linkEndpoint, c.path)
			requireRefusal(t, err, "a url with '/extra' appended", token)
		})
	}
}

func requireRefusal(t *testing.T, err error, what, token string) {
	t.Helper()
	if err == nil {
		t.Errorf("%v was read as the link", what)
	} else if strings.Contains(err.Error(), token) {
		t.Errorf("refusing %v, the error shows the token", what)
	}
}
