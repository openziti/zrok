//go:build linux

package browser

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/michaelquigley/df/dd"
)

const loadTimeout = 20 * time.Second

// violationBinding is the name of the function through which a page reports content security policy violations
const violationBinding = "__browserReportViolation"

// Page is one tab in a browser context of its own: no cookies, storage or cache are shared with another page. it
// records what the page requested and received, what failed, and what the page reported.
type Page struct {
	b         *Browser
	context   string
	target    string
	session   string
	downloads string
	unsub     func()

	mu       sync.Mutex
	records  Records
	byID     map[string]int
	started  map[string]string
	finished map[string]string
}

// Records is what a page did and reported since it was opened, or since the last Reset
type Records struct {
	Requests   []Request
	Failures   []string
	Console    []Message
	Exceptions []string
	Violations []Violation
}

// Request is a request the page made, and its response once it arrived
type Request struct {
	id       string
	URL      string
	Type     string
	Status   int
	MimeType string
	// Protocol, Issuer and Subject describe the TLS connection, for an https response
	Protocol string
	Issuer   string
	Subject  string
}

// Message is a console message or a log entry
type Message struct {
	Source string
	Level  string
	Text   string
	URL    string
}

// Violation is a content security policy violation the page reported; the page's own script names its fields
// 'directive', 'blocked' and 'source', which dd binds
type Violation struct {
	Directive string
	Blocked   string
	Source    string
}

// NewPage opens a page in a new browser context, with downloads allowed into a directory of its own
func (b *Browser) NewPage() (*Page, error) {
	p := &Page{b: b, byID: map[string]int{}, started: map[string]string{}, finished: map[string]string{}}
	var created struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := b.conn.call("Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, "", &created); err != nil {
		return nil, err
	}
	p.context = created.BrowserContextID
	var target struct {
		TargetID string `json:"targetId"`
	}
	if err := b.conn.call("Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": p.context}, "", &target); err != nil {
		return nil, err
	}
	p.target = target.TargetID
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := b.conn.call("Target.attachToTarget", map[string]any{"targetId": p.target, "flatten": true}, "", &attached); err != nil {
		return nil, err
	}
	p.session = attached.SessionID
	p.unsub = b.conn.subscribe(p.event)
	p.downloads = filepath.Join(b.dir, "downloads", p.context)
	if err := os.MkdirAll(p.downloads, 0o700); err != nil {
		return nil, err
	}
	if err := b.conn.call("Browser.setDownloadBehavior", map[string]any{"behavior": "allowAndName", "browserContextId": p.context,
		"downloadPath": p.downloads, "eventsEnabled": true}, "", nil); err != nil {
		return nil, err
	}
	for _, domain := range []string{"Page", "Runtime", "Log", "Network"} {
		if err := p.call(domain+".enable", nil, nil); err != nil {
			return nil, err
		}
	}
	if err := p.call("Runtime.addBinding", map[string]any{"name": violationBinding}, nil); err != nil {
		return nil, err
	}
	report := fmt.Sprintf(`document.addEventListener('securitypolicyviolation', (e) => %s(JSON.stringify({directive: e.violatedDirective, blocked: e.blockedURI, source: e.sourceFile})));`, violationBinding)
	if err := p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": report}, nil); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Page) call(method string, params, result any) error {
	return p.b.conn.call(method, params, p.session, result)
}

func (p *Page) event(m message) {
	if m.SessionID != p.session {
		// downloads are reported to the browser, by the frame that started them
		if m.SessionID == "" && (m.Method == "Browser.downloadWillBegin" || m.Method == "Browser.downloadProgress") {
			p.download(m)
		}
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch m.Method {
	case "Network.requestWillBeSent":
		var e struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
			Request   struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if json.Unmarshal(m.Params, &e) == nil {
			p.byID[e.RequestID] = len(p.records.Requests)
			p.records.Requests = append(p.records.Requests, Request{id: e.RequestID, URL: e.Request.URL, Type: e.Type})
		}
	case "Network.responseReceived":
		var e struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL             string `json:"url"`
				Status          int    `json:"status"`
				MimeType        string `json:"mimeType"`
				SecurityDetails *struct {
					Protocol    string `json:"protocol"`
					Issuer      string `json:"issuer"`
					SubjectName string `json:"subjectName"`
				} `json:"securityDetails"`
			} `json:"response"`
		}
		if json.Unmarshal(m.Params, &e) == nil {
			if i, found := p.byID[e.RequestID]; found {
				r := &p.records.Requests[i]
				r.URL, r.Status, r.MimeType = e.Response.URL, e.Response.Status, e.Response.MimeType
				if d := e.Response.SecurityDetails; d != nil {
					r.Protocol, r.Issuer, r.Subject = d.Protocol, d.Issuer, d.SubjectName
				}
			}
		}
	case "Network.loadingFailed":
		var e struct {
			RequestID     string `json:"requestId"`
			ErrorText     string `json:"errorText"`
			Canceled      bool   `json:"canceled"`
			BlockedReason string `json:"blockedReason"`
		}
		if json.Unmarshal(m.Params, &e) == nil && !e.Canceled {
			what := "a request"
			if i, found := p.byID[e.RequestID]; found {
				what = "'" + p.records.Requests[i].URL + "'"
			}
			p.records.Failures = append(p.records.Failures, fmt.Sprintf("%v failed: %v %v", what, e.ErrorText, e.BlockedReason))
		}
	case "Runtime.exceptionThrown":
		var e struct {
			Details struct {
				Text      string `json:"text"`
				Exception *struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(m.Params, &e) == nil {
			text := e.Details.Text
			if e.Details.Exception != nil && e.Details.Exception.Description != "" {
				text = e.Details.Exception.Description
			}
			p.records.Exceptions = append(p.records.Exceptions, text)
		}
	case "Runtime.consoleAPICalled":
		var e struct {
			Type string `json:"type"`
			Args []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(m.Params, &e) == nil {
			text := ""
			for _, a := range e.Args {
				if a.Value != nil {
					text += fmt.Sprint(a.Value) + " "
				} else {
					text += a.Description + " "
				}
			}
			p.records.Console = append(p.records.Console, Message{Source: "console", Level: e.Type, Text: text})
		}
	case "Log.entryAdded":
		var e struct {
			Entry Message `json:"entry"`
		}
		if json.Unmarshal(m.Params, &e) == nil {
			p.records.Console = append(p.records.Console, e.Entry)
		}
	case "Runtime.bindingCalled":
		var e struct {
			Name    string `json:"name"`
			Payload string `json:"payload"`
		}
		if json.Unmarshal(m.Params, &e) == nil && e.Name == violationBinding {
			var raw map[string]any
			var v Violation
			if json.Unmarshal([]byte(e.Payload), &raw) == nil && dd.Bind(&v, raw) == nil {
				p.records.Violations = append(p.records.Violations, v)
			}
		}
	}
}

func (p *Page) download(m message) {
	var e struct {
		FrameID string `json:"frameId"`
		GUID    string `json:"guid"`
		State   string `json:"state"`
	}
	if json.Unmarshal(m.Params, &e) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch m.Method {
	case "Browser.downloadWillBegin":
		// the main frame's ID is the page's target ID
		if e.FrameID == p.target {
			p.started[e.GUID] = e.GUID
		}
	case "Browser.downloadProgress":
		if _, ours := p.started[e.GUID]; ours && (e.State == "completed" || e.State == "canceled") {
			p.finished[e.GUID] = e.State
		}
	}
}

// Records returns a copy of what the page recorded
func (p *Page) Records() Records {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.records
	r.Requests = slices.Clone(r.Requests)
	r.Failures = slices.Clone(r.Failures)
	r.Console = slices.Clone(r.Console)
	r.Exceptions = slices.Clone(r.Exceptions)
	r.Violations = slices.Clone(r.Violations)
	return r
}

// Reset forgets what the page recorded
func (p *Page) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records = Records{}
	p.byID = map[string]int{}
}

// Viewport sets the page's size in CSS pixels, at one device pixel each; a narrow one is emulated as a mobile device
func (p *Page) Viewport(width, height int, mobile bool) error {
	return p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": mobile}, nil)
}

// ColorScheme sets the color scheme the page prefers: 'light' or 'dark'
func (p *Page) ColorScheme(scheme string) error {
	return p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}}, nil)
}

// Navigate loads target and waits until it has loaded. a navigation the browser refuses, such as one to a host whose
// certificate it does not accept, fails with the browser's reason.
func (p *Page) Navigate(target string) error {
	if err := p.mark(); err != nil {
		return err
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if err := p.call("Page.navigate", map[string]any{"url": target}, &nav); err != nil {
		return err
	}
	if nav.ErrorText != "" {
		return errors.New(nav.ErrorText)
	}
	return p.loaded()
}

// Evaluate runs a JavaScript expression in the page, awaiting a promise, and decodes its JSON value into out
func (p *Page) Evaluate(expression string, out any) error {
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := p.call("Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true, "awaitPromise": true}, &r); err != nil {
		return err
	}
	if d := r.ExceptionDetails; d != nil {
		if d.Exception != nil && d.Exception.Description != "" {
			return errors.New(d.Exception.Description)
		}
		return errors.New(d.Text)
	}
	if out == nil || len(r.Result.Value) == 0 {
		return nil
	}
	return json.Unmarshal(r.Result.Value, out)
}

// Click scrolls the first element matching selector into view and clicks its centre, as a user's pointer would
func (p *Page) Click(selector string) error {
	var box struct {
		Found bool    `json:"found"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
	}
	sel, _ := json.Marshal(selector)
	if err := p.Evaluate(fmt.Sprintf(`(() => { const e = document.querySelector(%s); if (!e) return {found: false};
		e.scrollIntoView({block: 'center', inline: 'center'}); const r = e.getBoundingClientRect();
		return {found: true, x: r.x + r.width / 2, y: r.y + r.height / 2}; })()`, sel), &box); err != nil {
		return err
	}
	if !box.Found {
		return fmt.Errorf("nothing matches '%v'", selector)
	}
	for _, kind := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		if err := p.call("Input.dispatchMouseEvent", map[string]any{"type": kind, "x": box.X, "y": box.Y, "button": "left", "clickCount": 1}, nil); err != nil {
			return err
		}
	}
	return nil
}

// ClickAndWait clicks as Click does and waits until the navigation it starts has loaded
func (p *Page) ClickAndWait(selector string) error {
	if err := p.mark(); err != nil {
		return err
	}
	if err := p.Click(selector); err != nil {
		return err
	}
	return p.loaded()
}

// Type types text into the focused element, one key at a time, each pressed and released
func (p *Page) Type(text string) error {
	for _, r := range text {
		k := string(r)
		if err := p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "text": k, "key": k}, nil); err != nil {
			return err
		}
		if err := p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": k}, nil); err != nil {
			return err
		}
	}
	return nil
}

// Backspace presses and releases the backspace key n times
func (p *Page) Backspace(n int) error {
	for i := 0; i < n; i++ {
		for _, kind := range []string{"rawKeyDown", "keyUp"} {
			if err := p.call("Input.dispatchKeyEvent", map[string]any{"type": kind, "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// ResponseBody returns the body of the page's most recent response for url
func (p *Page) ResponseBody(url string) ([]byte, error) {
	id := ""
	for _, r := range p.Records().Requests {
		if r.URL == url && r.Status != 0 {
			id = r.id
		}
	}
	if id == "" {
		return nil, fmt.Errorf("the page received no response for '%v'", url)
	}
	var body struct {
		Body          string `json:"body"`
		Base64Encoded bool   `json:"base64Encoded"`
	}
	if err := p.call("Network.getResponseBody", map[string]any{"requestId": id}, &body); err != nil {
		return nil, err
	}
	if body.Base64Encoded {
		return base64.StdEncoding.DecodeString(body.Body)
	}
	return []byte(body.Body), nil
}

// Download clicks as Click does and waits for the download it starts, returning the downloaded file's content
func (p *Page) Download(selector string, timeout time.Duration) ([]byte, error) {
	p.mu.Lock()
	before := len(p.finished)
	p.mu.Unlock()
	if err := p.Click(selector); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		p.mu.Lock()
		var guid, state string
		if len(p.finished) > before {
			for g, s := range p.finished {
				if _, read := p.started[g]; read {
					guid, state = g, s
				}
			}
		}
		p.mu.Unlock()
		if guid != "" {
			p.mu.Lock()
			delete(p.started, guid)
			delete(p.finished, guid)
			p.mu.Unlock()
			if state != "completed" {
				return nil, fmt.Errorf("the download was '%v'", state)
			}
			return os.ReadFile(filepath.Join(p.downloads, guid))
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("no download completed within %v", timeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Close disposes of the page's browser context
func (p *Page) Close() error {
	p.unsub()
	return p.b.conn.call("Target.disposeBrowserContext", map[string]any{"browserContextId": p.context}, "", nil)
}

// mark marks the current document, so that loaded can tell when another has replaced it
func (p *Page) mark() error {
	return p.Evaluate("window.__browserMark = true", nil)
}

// loaded waits until a document without the mark has finished loading, and fails on the browser's error page
func (p *Page) loaded() error {
	deadline := time.Now().Add(loadTimeout)
	for {
		var state struct {
			Marked bool   `json:"marked"`
			Ready  string `json:"ready"`
			Href   string `json:"href"`
		}
		err := p.Evaluate(`({marked: window.__browserMark === true, ready: document.readyState, href: location.href})`, &state)
		if err == nil && !state.Marked && state.Ready == "complete" {
			if len(state.Href) >= 13 && state.Href[:13] == "chrome-error:" {
				return errors.New("the browser showed its error page")
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the page did not load within %v", loadTimeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
