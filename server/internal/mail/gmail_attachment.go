package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/yuudi/mailslot/server/internal/model"
)

const (
	gmailAttachmentEnvelopeLimit = 8 << 10
	// Inline attachments arrive inside the message's MIME tree. Allow space
	// for the rest of the message even if the requested part's limit is small.
	gmailInlineResponseLimit = 96 << 20
)

func (p *cloud) downloadGmailInline(ctx context.Context, path, partID string, w io.Writer) error {
	fields := url.QueryEscape("payload(partId,body(data,size),parts)")
	return p.getResponse(ctx, path+"?format=full&fields="+fields, func(resp *http.Response) error {
		if resp.ContentLength > gmailInlineResponseLimit {
			return model.ErrAttachmentUnavailable
		}
		return decodeGmailInline(w, resp.Body, partID, gmailInlineResponseLimit)
	})
}

func decodeGmailInline(w io.Writer, body io.ReadCloser, partID string, limit int64) error {
	var msg struct{ Payload *gmailPart }
	body = http.MaxBytesReader(nil, body, limit)
	if err := json.NewDecoder(body).Decode(&msg); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return model.ErrAttachmentUnavailable
		}
		return err
	}
	if msg.Payload == nil {
		return errScan
	}
	part := msg.Payload.find(partID)
	if part == nil {
		return errScan
	}
	data := part.Body.Data
	encoding := base64.RawURLEncoding.Strict()
	if strings.HasSuffix(data, "=") {
		encoding = base64.URLEncoding.Strict()
	}
	n, err := io.Copy(w, base64.NewDecoder(encoding, strings.NewReader(data)))
	if err == nil && part.Body.Size > 0 && part.Body.Size != n {
		return errScan
	}
	return err
}

// Decode the small JSON envelope with encoding/json. A string token would
// allocate the entire encoded attachment, so stream the data value separately.
func decodeGmailAttachment(w io.Writer, body io.Reader) error {
	header := &io.LimitedReader{R: body, N: gmailAttachmentEnvelopeLimit}
	dec := json.NewDecoder(header)
	if t, err := dec.Token(); err != nil {
		return err
	} else if t != json.Delim('{') {
		return errScan
	}
	var size *int64
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		switch key {
		case "data":
			// Buffered includes the colon and any data read ahead by JSON.
			r := bufio.NewReader(io.MultiReader(dec.Buffered(), body))
			n, err := decodeGmailData(w, r)
			if err != nil {
				return err
			}
			if size != nil && *size != n {
				return errScan
			}
			// Let encoding/json validate the rest of the object, including
			// a possible size after data. Replace the streamed field with
			// a placeholder so any second data field is detectable.
			tail, err := io.ReadAll(io.LimitReader(r, gmailAttachmentEnvelopeLimit+1))
			if err != nil {
				return err
			}
			var rest struct {
				Data json.RawMessage
				Size *int64
			}
			if len(tail) > gmailAttachmentEnvelopeLimit || json.Unmarshal(append([]byte(`{"_":null`), tail...), &rest) != nil ||
				rest.Data != nil || rest.Size != nil && *rest.Size != n {
				return errScan
			}
			return nil
		case "size":
			if err := dec.Decode(&size); err != nil {
				return err
			}
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return err
			}
		}
	}

	// Gmail can omit data for an empty attachment.
	if size == nil || *size != 0 {
		return errScan
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF || header.N == 0 {
		return errScan
	}
	return nil
}

func decodeGmailData(w io.Writer, r *bufio.Reader) (int64, error) {
	b, err := gmailJSONByte(r)
	if err != nil {
		return 0, err
	}
	if b != ':' {
		return 0, errScan
	}
	b, err = gmailJSONByte(r)
	if err != nil {
		return 0, err
	}
	switch b {
	case '"':
		return io.Copy(w, base64.NewDecoder(base64.RawURLEncoding.Strict(), &gmailBase64Reader{source: r}))
	case 'n':
		var end [3]byte
		if _, err := io.ReadFull(r, end[:]); err != nil {
			return 0, err
		}
		if string(end[:]) == "ull" {
			return 0, nil
		}
	}
	return 0, errScan
}

func gmailJSONByte(r *bufio.Reader) (byte, error) {
	for range gmailAttachmentEnvelopeLimit {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return b, nil
		}
	}
	return 0, errScan
}

// Gmail uses URL-safe Base64 and can omit padding. Use Go's raw decoder for
// both forms while rejecting data after padding and requiring the closing quote.
type gmailBase64Reader struct {
	source  *bufio.Reader
	encoded int64
	padding int
	done    bool
}

func (r *gmailBase64Reader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) {
		b, err := r.source.ReadByte()
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return n, err
		}
		if b == '"' {
			r.done = true
			if r.padding > 0 && (r.encoded+int64(r.padding))%4 != 0 {
				return n, errScan
			}
			return n, io.EOF
		}
		if b == '\\' {
			var escape [5]byte
			if _, err := io.ReadFull(r.source, escape[:]); err != nil {
				return n, err
			}
			value, err := strconv.ParseUint(string(escape[1:]), 16, 7)
			if escape[0] != 'u' || err != nil {
				return n, errScan
			}
			b = byte(value)
		}
		if b == '=' {
			r.padding++
			if r.padding > 2 {
				return n, errScan
			}
			continue
		}
		if b < ' ' || r.padding > 0 {
			return n, errScan
		}
		p[n] = b
		n++
		r.encoded++
	}
	return n, nil
}
