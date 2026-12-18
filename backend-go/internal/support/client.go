package support

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/mail"
	"net/textproto"
	"os"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// DefaultAppKey is vq-db's key for Sevana's support system (feedbackd's
// X-App-Key, app "vq-db"). Like every app key it ships inside the program:
// it routes reports to vq-db and filters casual abuse; feedbackd's size caps
// and rate limit are the protection (support-system's AGENTS.md "Known
// limits"). support.app-key replaces it.
const DefaultAppKey = "159b50a458193a7a19c968fe3a0206b76cf282cb8e749abd"

// Report is what the admin writes about the bundle.
type Report struct {
	Kind    string // bug | question | feedback
	Message string
	Email   string
	Name    string
}

// Limits of the support system (feedbackd).
const (
	maxMessageBytes = 20000
	maxFieldRunes   = 200
	maxMetadata     = 64 << 10
)

// Validate normalizes a report and checks it against the support system's
// rules, so a mistake is caught before the bundle is built.
func (r Report) Validate() (Report, error) {
	r.Kind = strings.ToLower(strings.TrimSpace(r.Kind))
	if r.Kind == "" {
		r.Kind = "bug"
	}
	switch r.Kind {
	case "bug", "question", "feedback":
	default:
		return r, errors.New("the kind must be bug, question or feedback")
	}
	r.Message = strings.TrimSpace(strings.ReplaceAll(r.Message, "\r\n", "\n"))
	if r.Message == "" {
		return r, errors.New("describe the problem: the message is required")
	}
	if len(r.Message) > maxMessageBytes || !utf8.ValidString(r.Message) {
		return r, fmt.Errorf("the message is longer than %d bytes", maxMessageBytes)
	}
	r.Name = strings.TrimSpace(r.Name)
	if utf8.RuneCountInString(r.Name) > maxFieldRunes {
		return r, errors.New("the name is too long")
	}
	if e := strings.TrimSpace(r.Email); e != "" {
		addr, err := mail.ParseAddress(e)
		if err != nil {
			return r, errors.New("the email is not a valid address")
		}
		r.Email = addr.Address
	} else {
		r.Email = ""
	}
	return r, nil
}

// Client uploads bundles to the support system.
type Client struct {
	URL        string // base URL; the report goes to URL + "/api/v1/feedback"
	AppKey     string
	UserAgent  string
	AppVersion string
	OS         string
	HTTP       *http.Client
}

// Upload posts the report with the bundle at path as its one attachment and
// returns the support system's ticket number. sent counts the bytes sent so
// far (the request's total is the returned body size, see uploadSize).
func (c *Client) Upload(ctx context.Context, rep Report, metadata map[string]any, path, filename string, sent *atomic.Int64) (int64, error) {
	meta, err := json.Marshal(metadata)
	if err != nil {
		return 0, err
	}
	if len(meta) > maxMetadata {
		meta, _ = json.Marshal(map[string]any{"source": "vq-db", "note": "metadata too large; see manifest.json"})
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}

	// The fields and the file's part header go first, then the file, then
	// the closing boundary: the length is known, so no chunked upload.
	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	fields := [][2]string{
		{"kind", rep.Kind}, {"message", rep.Message}, {"email", rep.Email}, {"name", rep.Name},
		{"app_version", c.AppVersion}, {"os", c.OS}, {"metadata", string(meta)},
	}
	for _, kv := range fields {
		if kv[1] == "" {
			continue
		}
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			return 0, err
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="attachments"; filename=%q`, filename))
	h.Set("Content-Type", "application/zip")
	if _, err := mw.CreatePart(h); err != nil {
		return 0, err
	}
	tail := "\r\n--" + mw.Boundary() + "--\r\n"
	body := io.MultiReader(bytes.NewReader(head.Bytes()), f, strings.NewReader(tail))
	size := int64(head.Len()) + st.Size() + int64(len(tail))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+"/api/v1/feedback",
		&countingReader{r: body, n: sent})
	if err != nil {
		return 0, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-App-Key", c.AppKey)
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("the support system is not reachable: %w", err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		ID    int64  `json:"id"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(answer, &out)
	if resp.StatusCode == http.StatusCreated && out.ID > 0 {
		return out.ID, nil
	}
	return 0, uploadError(resp, out.Error)
}

// uploadError explains a refused upload.
func uploadError(resp *http.Response, detail string) error {
	var msg string
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		msg = "the support system refused vq-db's key (support.app-key)"
	case http.StatusRequestEntityTooLarge:
		msg = "the bundle is larger than the support system accepts: leave out the audio or select fewer calls, or download it"
	case http.StatusTooManyRequests:
		msg = "too many reports from this address in the last hour; try again later"
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			msg += " (in " + ra + " s)"
		}
	default:
		msg = "the support system answered " + resp.Status
	}
	if detail != "" {
		msg += ": " + detail
	}
	return errors.New(msg)
}

type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.n != nil {
		c.n.Add(int64(n))
	}
	return n, err
}
