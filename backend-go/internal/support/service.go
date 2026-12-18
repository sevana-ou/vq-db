package support

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
)

// Config is the `support:` block as the service uses it.
type Config struct {
	Enabled     bool
	URL         string
	AppKey      string // empty = DefaultAppKey
	MaxUploadMB int
	Timeout     time.Duration
}

// Service is the dashboard's "Send to support": it estimates, builds and
// uploads bundles, one upload at a time, in the background.
type Service struct {
	cfg    Config
	src    *Source
	client *Client

	mu      sync.Mutex
	jobs    []*Job // newest last, at most maxJobs
	running bool
}

const maxJobs = 20

// ErrBusy is returned while another bundle is being sent.
var ErrBusy = errors.New("another bundle is being sent; wait for it to finish")

// ErrDisabled is returned when support.enabled is false.
var ErrDisabled = errors.New("sending to support is turned off (support.enabled)")

// NewService builds the service; src.Version is sent as the app version.
func NewService(cfg Config, src *Source) *Service {
	if cfg.AppKey == "" {
		cfg.AppKey = DefaultAppKey
	}
	if cfg.MaxUploadMB <= 0 {
		cfg.MaxUploadMB = 200
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Minute
	}
	return &Service{
		cfg: cfg,
		src: src,
		client: &Client{
			URL:        cfg.URL,
			AppKey:     cfg.AppKey,
			UserAgent:  "vq-db/" + src.Version,
			AppVersion: src.Version,
			OS:         runtime.GOOS + "/" + runtime.GOARCH,
			HTTP:       &http.Client{},
		},
	}
}

// Enabled reports whether bundles may be sent (support.enabled). A disabled
// service still builds downloads.
func (s *Service) Enabled() bool { return s.cfg.Enabled }

// Host is the support system's host name, shown on the form.
func (s *Service) Host() string {
	if u, err := url.Parse(s.cfg.URL); err == nil && u.Host != "" {
		return u.Host
	}
	return s.cfg.URL
}

// MaxUploadBytes is the largest bundle sent.
func (s *Service) MaxUploadBytes() int64 { return int64(s.cfg.MaxUploadMB) << 20 }

// ----- estimate ----- //

// Item is one selected call or stream as the form lists it.
type Item struct {
	ID         string
	Found      bool
	Caller     string // calls
	Callee     string
	Start      int64 // ms; 0 = unknown
	Streams    int   // streams with stored audio (calls)
	AudioBytes int64
	MixBytes   int64 // the call recording's estimated size
	InCall     bool  // a stream whose call is selected too: not counted twice
}

// Estimate is the selection with the bundle's expected size.
type Estimate struct {
	Calls   []Item
	Streams []Item
	// Bytes of the bundle with every option on, split by option
	AudioBytes int64
	MixBytes   int64
	BaseBytes  int64 // reports, SIP messages, manifest (a rough guess)
}

// Size is the expected bundle size for opts.
func (e Estimate) Size(opts Options) int64 {
	n := e.BaseBytes
	if opts.Audio {
		n += e.AudioBytes
	}
	if opts.CallMix {
		n += e.MixBytes
	}
	if opts.Log {
		n += maxLogTail / 4
	}
	return n
}

// Estimate looks the selection up: what is there and how large the bundle
// will be.
func (s *Service) Estimate(sel Selection) (Estimate, error) {
	sel = sel.Normalize()
	db := s.src.DB
	var e Estimate
	e.BaseBytes = 16 << 10
	inCalls := map[string]bool{}
	for _, id := range sel.Calls {
		inCalls[id] = true
	}
	for _, id := range sel.Calls {
		it := Item{ID: id}
		rows, err := api.GetSipCallList(db, nil, nil, 1, 0, id, "")
		if err != nil {
			return e, err
		}
		if len(rows) > 0 {
			c := api.SipCallSummaryToJSON(rows[0])
			it.Found = true
			it.Caller, _ = c["caller"].(string)
			it.Callee, _ = c["callee"].(string)
			it.Start = toInt64(c["start_timestamp"])
		}
		var first, last int64
		err = db.QueryRow("select count(distinct rtpmon_audio.stream_id), coalesce(sum(length(rtpmon_audio.audio_wav)), 0),"+
			" coalesce(min(rtpmon_audio.start_timestamp), 0), coalesce(max(rtpmon_audio.end_timestamp), 0)"+
			" from rtpmon_audio inner join rtpmon_streams on rtpmon_streams.stream_id = rtpmon_audio.stream_id"+
			" where rtpmon_streams.sip_callid = ?", id).Scan(&it.Streams, &it.AudioBytes, &first, &last)
		if err != nil {
			return e, err
		}
		if it.Streams > 0 && last > first {
			// 16 kHz, 16-bit, two channels
			it.MixBytes = (last - first) * 64
			if max := int64(api.MaxMixSeconds) * 64000; it.MixBytes > max {
				it.MixBytes = 0
			}
		}
		e.Calls = append(e.Calls, it)
		e.AudioBytes += it.AudioBytes
		e.MixBytes += it.MixBytes
		e.BaseBytes += 64<<10 + int64(it.Streams)*48<<10
	}
	for _, id := range sel.Streams {
		it := Item{ID: id}
		final, err := api.GetStreamFinal(db, id)
		if err != nil {
			return e, err
		}
		var rows int
		err = db.QueryRow("select count(rtpmon_audio.id), coalesce(sum(length(rtpmon_audio.audio_wav)), 0)"+
			" from rtpmon_audio inner join rtpmon_streams on rtpmon_streams.stream_id = rtpmon_audio.stream_id"+
			" where rtpmon_streams.link_id = ?", id).Scan(&rows, &it.AudioBytes)
		if err != nil {
			return e, err
		}
		it.Found = final != nil || rows > 0
		if final != nil {
			it.Caller, _ = final["sip_source"].(string)
			it.Callee, _ = final["sip_destination"].(string)
			it.Start = toInt64(final["start_timestamp"])
		}
		if !it.Found {
			// an active stream has interval rows but no final one yet
			if hist, err := api.GetStreamHistory(db, id); err == nil && len(hist) > 0 {
				it.Found = true
			}
		}
		if final != nil && inCalls[toString(final["sip_callid"])] {
			// written once, in its call's folder
			it.InCall = true
		} else {
			e.AudioBytes += it.AudioBytes
			e.BaseBytes += 64 << 10
		}
		e.Streams = append(e.Streams, it)
	}
	return e, nil
}

// ----- jobs ----- //

// Job states.
const (
	StatePacking   = "packing"
	StateUploading = "uploading"
	StateDone      = "done"
	StateFailed    = "failed"
)

// Job is one bundle being sent, or sent.
type Job struct {
	ID      string
	Created time.Time
	Calls   int
	Streams int

	mu     sync.Mutex
	state  string
	total  int64 // the bundle's size
	ticket int64
	err    string
	sent   atomic.Int64
}

// JobView is a job's state at one moment.
type JobView struct {
	ID       string
	Created  time.Time
	Calls    int
	Streams  int
	State    string
	Total    int64
	Sent     int64
	Ticket   int64
	Error    string
	Finished bool
}

// Percent is the upload's progress.
func (v JobView) Percent() int {
	if v.Total <= 0 {
		return 0
	}
	p := int(v.Sent * 100 / v.Total)
	if p > 100 {
		p = 100
	}
	return p
}

func (j *Job) view() JobView {
	j.mu.Lock()
	defer j.mu.Unlock()
	return JobView{
		ID: j.ID, Created: j.Created, Calls: j.Calls, Streams: j.Streams,
		State: j.state, Total: j.total, Sent: j.sent.Load(), Ticket: j.ticket, Error: j.err,
		Finished: j.state == StateDone || j.state == StateFailed,
	}
}

func (j *Job) set(f func()) {
	j.mu.Lock()
	f()
	j.mu.Unlock()
}

// Send validates the report and starts sending the bundle of sel in the
// background; Job follows it.
func (s *Service) Send(sel Selection, opts Options, rep Report) (string, error) {
	if !s.cfg.Enabled {
		return "", ErrDisabled
	}
	sel = sel.Normalize()
	if sel.Empty() {
		return "", errors.New("nothing is selected")
	}
	rep, err := rep.Validate()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return "", ErrBusy
	}
	s.running = true
	job := &Job{ID: newID(), Created: time.Now(), Calls: len(sel.Calls), Streams: len(sel.Streams), state: StatePacking}
	s.jobs = append(s.jobs, job)
	if len(s.jobs) > maxJobs {
		s.jobs = s.jobs[len(s.jobs)-maxJobs:]
	}
	s.mu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				job.set(func() { job.state, job.err = StateFailed, fmt.Sprint("internal error: ", r) })
			}
			s.mu.Lock()
			s.running = false
			s.mu.Unlock()
		}()
		s.run(job, sel, opts, rep)
	}()
	return job.ID, nil
}

func (s *Service) run(job *Job, sel Selection, opts Options, rep Report) {
	fail := func(err error) {
		job.set(func() { job.state, job.err = StateFailed, err.Error() })
		slog.Warn("support: sending the bundle failed", "job", job.ID, "err", err)
	}
	path, m, err := s.BuildFile(sel, opts)
	if err != nil {
		fail(fmt.Errorf("building the bundle failed: %w", err))
		return
	}
	defer os.Remove(path)
	st, err := os.Stat(path)
	if err != nil {
		fail(err)
		return
	}
	if st.Size() > s.MaxUploadBytes() {
		fail(fmt.Errorf("the bundle is %s, more than the %d MB the support system accepts: leave out the call recording or the audio, select fewer calls, or download the bundle",
			FormatSize(st.Size()), s.cfg.MaxUploadMB))
		return
	}
	job.set(func() { job.state, job.total = StateUploading, st.Size() })
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Timeout)
	defer cancel()
	ticket, err := s.client.Upload(ctx, rep, m.Summary(), path, BundleName(m.Created), &job.sent)
	if err != nil {
		fail(err)
		return
	}
	job.set(func() { job.state, job.ticket = StateDone, ticket })
	slog.Info("support: bundle sent", "job", job.ID, "ticket", ticket, "bytes", st.Size(),
		"calls", len(m.Calls), "streams", len(m.Streams))
}

// Job returns a job's state.
func (s *Service) Job(id string) (JobView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			return j.view(), true
		}
	}
	return JobView{}, false
}

// Jobs returns the recent jobs, newest first.
func (s *Service) Jobs() []JobView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]JobView, 0, len(s.jobs))
	for i := len(s.jobs) - 1; i >= 0; i-- {
		out = append(out, s.jobs[i].view())
	}
	return out
}

// BuildFile writes the bundle of sel to a temporary file and returns its
// path (the caller removes it) and manifest.
func (s *Service) BuildFile(sel Selection, opts Options) (string, *Manifest, error) {
	f, err := os.CreateTemp("", "vq-db-support-*.zip")
	if err != nil {
		return "", nil, err
	}
	m, err := s.src.Build(f, sel, opts)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	return f.Name(), m, nil
}

// BundleName is the zip's file name.
func BundleName(t time.Time) string {
	return "vq-db-support-" + t.UTC().Format("20060102-150405") + ".zip"
}

// FormatSize renders a byte count for people.
func FormatSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

func toString(v any) string {
	s, _ := v.(string)
	return s
}
