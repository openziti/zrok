package smtptest

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
)

// Message is a delivered message with its text parts decoded.
type Message struct {
	Header mail.Header
	Parts  []Part
}

// Part is one leaf body part, decoded from its transfer encoding.
type Part struct {
	ContentType string
	Body        string
}

// ParseMessage parses delivered message data, descending into multipart bodies.
func ParseMessage(t *testing.T, data []byte) *Message {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("parsing delivered message: %v", err)
	}
	out := &Message{Header: msg.Header}
	if err := collectParts(msg.Header, msg.Body, &out.Parts); err != nil {
		t.Fatalf("parsing delivered message body: %v", err)
	}
	return out
}

// ContentTypes lists the media types of the leaf parts in delivery order.
func (m *Message) ContentTypes() []string {
	var types []string
	for _, p := range m.Parts {
		types = append(types, p.ContentType)
	}
	return types
}

// Part returns the body of the first part with the media type, or false.
func (m *Message) Part(contentType string) (string, bool) {
	for _, p := range m.Parts {
		if p.ContentType == contentType {
			return p.Body, true
		}
	}
	return "", false
}

// header is satisfied by both mail.Header and a part's textproto.MIMEHeader.
type header interface {
	Get(string) string
}

func collectParts(h header, body io.Reader, parts *[]Part) error {
	mediaType, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		return err
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		r := multipart.NewReader(body, params["boundary"])
		for {
			p, err := r.NextRawPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := collectParts(p.Header, p, parts); err != nil {
				return err
			}
		}
	}
	decoded, err := decode(h.Get("Content-Transfer-Encoding"), body)
	if err != nil {
		return err
	}
	*parts = append(*parts, Part{ContentType: mediaType, Body: decoded})
	return nil
}

func decode(encoding string, body io.Reader) (string, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	}
	b, err := io.ReadAll(body)
	return string(b), err
}
