// Package transcribe turns the decoded audio vq-core publishes into text. vq-db
// does not run a speech model itself (the binary stays CGo-free): it sends a
// finished stream's audio, as 16 kHz mono WAV, to an external speech-to-text
// service speaking the OpenAI-compatible POST /v1/audio/transcriptions (the
// OpenAI, the vq-transcribe service (NVIDIA Parakeet), the Parakeet NIM, Groq,
// ...) and stores the text in
// rtpmon_transcripts.
package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Segment is a timed piece of a result, in seconds from the start of the audio sent.
type Segment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

// Result is what the service heard.
type Result struct {
	Text     string    `json:"text"`
	Language string    `json:"language"`
	Segments []Segment `json:"segments"`
}

// StatusError is a response the service answered with a non-2xx status.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("transcription service answered %d: %s", e.Code, e.Body)
}

// Transient reports whether an error may go away on a retry: the service
// unreachable, timing out, overloaded or failing (5xx, 429, 408).
func Transient(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code >= 500 || se.Code == http.StatusTooManyRequests || se.Code == http.StatusRequestTimeout
	}
	return err != nil
}

// Client posts WAV audio to an OpenAI-compatible transcription endpoint.
type Client struct {
	URL      string
	Model    string // `model` form field; empty = not sent
	Language string // `language` form field; empty = not sent
	APIKey   string // bearer token; empty = no Authorization header
	HTTP     *http.Client
	// plainJSON is set once the service refused response_format=verbose_json
	// (the format that carries timed segments): later requests ask for json.
	plainJSON atomic.Bool
}

// NewClient returns a Client with the given per-request timeout.
func NewClient(url, model, language, apiKey string, timeout time.Duration) *Client {
	return &Client{URL: url, Model: model, Language: language, APIKey: apiKey, HTTP: &http.Client{Timeout: timeout}}
}

// Transcribe sends one WAV file. It asks for verbose_json (timed segments)
// and falls back to json for good when the service rejects that.
func (c *Client) Transcribe(ctx context.Context, wav []byte) (Result, error) {
	if !c.plainJSON.Load() {
		res, err := c.post(ctx, wav, "verbose_json")
		var se *StatusError
		if errors.As(err, &se) && (se.Code == http.StatusBadRequest || se.Code == http.StatusUnprocessableEntity) {
			c.plainJSON.Store(true)
		} else {
			return res, err
		}
	}
	return c.post(ctx, wav, "json")
}

func (c *Client) post(ctx context.Context, wav []byte, format string) (Result, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		return Result{}, err
	}
	part.Write(wav)
	fields := [][2]string{{"response_format", format}, {"model", c.Model}, {"language", c.Language}}
	if format == "verbose_json" {
		fields = append(fields, [2]string{"timestamp_granularities[]", "segment"})
	}
	for _, f := range fields {
		if f[1] != "" {
			mw.WriteField(f[0], f[1])
		}
	}
	mw.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, &body)
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return Result{}, err
	}
	if resp.StatusCode/100 != 2 {
		return Result{}, &StatusError{Code: resp.StatusCode, Body: strings.TrimSpace(string(data[:min(len(data), 300)]))}
	}
	var res Result
	if err := json.Unmarshal(data, &res); err != nil {
		// a service answering in plain text
		if strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
			return Result{}, fmt.Errorf("transcription service: bad JSON: %w", err)
		}
		res.Text = string(data)
	}
	res.Text = strings.TrimSpace(res.Text)
	return res, nil
}
