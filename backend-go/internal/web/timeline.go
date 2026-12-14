package web

import (
	"fmt"
	"strings"

	"github.com/sevana-ou/vq-db/internal/model"
)

// agentChip is a chunk's turn-taking estimate of the stream's sender as a chip;
// nil when the chunk carries none.
type agentChip struct {
	Tone  string
	Text  string
	Title string
}

// agentView shapes a chunk's agent_class / agent_score / agent_turns.
func agentView(class, score, turns any) *agentChip {
	if class == nil {
		return nil
	}
	title := fmt.Sprintf("Turn taking of the sender so far: %d replies", toI64(turns))
	switch class {
	case model.ClassUnknown:
		return &agentChip{Tone: "neutral provisional", Text: "no score yet", Title: title + "; too few to score"}
	case model.ClassAgent:
		return &agentChip{Tone: "info", Text: fmt.Sprintf("🤖 agent %.2f", toF64(score)), Title: title}
	case model.ClassHuman:
		return &agentChip{Tone: "positive", Text: fmt.Sprintf("human %.2f", toF64(score)), Title: title}
	}
	return &agentChip{Tone: "neutral", Text: fmt.Sprintf("uncertain %.2f", toF64(score)), Title: title}
}

// The estimates timeline on the stream page: the synthetic speech score and
// the turn-taking (agent) score of each chunk, 0..1, over the stream's time.
const (
	tlWidth  = 720.0
	tlHeight = 160.0
	tlLeft   = 34.0 // room for the 0..1 axis labels
	tlRight  = 8.0
	tlTop    = 8.0
	tlBottom = 22.0 // room for the time labels
)

type timelinePoint struct {
	X, Y        string
	Provisional bool
	Title       string
}

type timelineSeries struct {
	Segments []string // polyline point lists, split where the series has no value
	Points   []timelinePoint
}

type timelineLine struct {
	Y, Label string
}

type timelineChart struct {
	ViewBox   string
	Left      string
	Right     string
	Bottom    string
	Lines     []timelineLine // horizontal score levels
	TimeTicks []timelineLine // Y holds the x position here
	Synthetic timelineSeries
	Agent     timelineSeries
}

type timelineSample struct {
	t           float64 // seconds from the stream start (chunk end)
	value       float64
	ok          bool
	provisional bool
}

// buildTimeline draws the chunks' estimates; nil when no chunk has one.
func buildTimeline(chunks []map[string]any) *timelineChart {
	var synth, agent []timelineSample
	maxT := 0.0
	seen := false
	for _, c := range chunks {
		t := toF64(c["end_time"])
		maxT = max(maxT, t)
		s := timelineSample{t: t}
		if v := c["synthetic_score"]; v != nil {
			s.value, s.ok = toF64(v), true
		} else if v := c["synthetic_provisional_score"]; v != nil {
			s.value, s.ok, s.provisional = toF64(v), true, true
		}
		synth = append(synth, s)
		a := timelineSample{t: t}
		if v := c["agent_score"]; v != nil {
			a.value, a.ok = toF64(v), true
		}
		agent = append(agent, a)
		seen = seen || s.ok || a.ok
	}
	if !seen {
		return nil
	}
	if maxT <= 0 {
		maxT = 1
	}
	plotW := tlWidth - tlLeft - tlRight
	plotH := tlHeight - tlTop - tlBottom
	x := func(t float64) float64 { return tlLeft + plotW*t/maxT }
	y := func(v float64) float64 { return tlTop + plotH*(1-min(max(v, 0), 1)) }
	f := func(v float64) string { return fmt.Sprintf("%.1f", v) }

	series := func(samples []timelineSample, name string) timelineSeries {
		var out timelineSeries
		var seg []string
		flush := func() {
			if len(seg) > 0 {
				out.Segments = append(out.Segments, strings.Join(seg, " "))
			}
			seg = nil
		}
		for _, s := range samples {
			if !s.ok {
				flush()
				continue
			}
			px, py := f(x(s.t)), f(y(s.value))
			seg = append(seg, px+","+py)
			title := fmt.Sprintf("%s %.2f at %.0f s", name, s.value, s.t)
			if s.provisional {
				title += " (provisional)"
			}
			out.Points = append(out.Points, timelinePoint{X: px, Y: py, Provisional: s.provisional, Title: title})
		}
		flush()
		return out
	}

	chart := &timelineChart{
		ViewBox:   fmt.Sprintf("0 0 %.0f %.0f", tlWidth, tlHeight),
		Left:      f(tlLeft),
		Right:     f(tlWidth - tlRight),
		Bottom:    f(tlTop + plotH),
		Synthetic: series(synth, "Synthetic speech"),
		Agent:     series(agent, "Agent score"),
	}
	for _, v := range []float64{0, model.HumanScoreThreshold, 0.5, model.AgentScoreThreshold, 1} {
		chart.Lines = append(chart.Lines, timelineLine{Y: f(y(v)), Label: fmt.Sprintf("%.1f", v)})
	}
	step := tickStep(maxT)
	for t := 0.0; t <= maxT+1e-9; t += step {
		chart.TimeTicks = append(chart.TimeTicks, timelineLine{Y: f(x(t)), Label: fmt.Sprintf("%.0f s", t)})
	}
	return chart
}

// tickStep picks a round time step giving at most about 8 ticks.
func tickStep(maxT float64) float64 {
	for _, s := range []float64{5, 10, 15, 30, 60, 120, 300, 600, 900, 1800, 3600} {
		if maxT/s <= 8 {
			return s
		}
	}
	return 7200
}
