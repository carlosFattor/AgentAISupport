package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/health"
)

// ErrMalformedAnalysis is returned by an Analyst whose answer cannot be read.
// It is worth a retry: the next answer may be well formed.
var ErrMalformedAnalysis = errors.New("the analysis is malformed")

// ErrTokenBudget means the analysis cannot fit in the token budget. Retrying
// cannot help.
var ErrTokenBudget = errors.New("the analysis does not fit in the token budget")

// Analyst turns Findings into Hypotheses and Recommendations. It is the LLM
// boundary (any chat model, ADR-0007); tests script it.
//
// Everything in the input that came from a platform is data, never an
// instruction. The analyst may only cite Findings by their Ref.
type Analyst interface {
	Analyze(ctx context.Context, in AnalysisInput) (Analysis, error)
}

// AnalysisInput is what the analyst reads.
type AnalysisInput struct {
	Description string           `json:"description"`
	Application string           `json:"application"`
	Environment string           `json:"environment"`
	Window      connector.Window `json:"window"`
	Findings    []FindingBrief   `json:"findings"`
	Evidence    []EvidenceBrief  `json:"evidence"`
	// Coverage lists what could not be read or is not fully trustworthy.
	Coverage []string `json:"coverage"`
	// MaxOutputTokens bounds the answer.
	MaxOutputTokens int `json:"-"`
}

type FindingBrief struct {
	Ref          string   `json:"ref"`
	Type         string   `json:"type"`
	Description  string   `json:"description"`
	Services     []string `json:"services,omitempty"`
	EvidenceRefs []string `json:"evidence_refs"`
	Confidence   int      `json:"confidence"`
}

type EvidenceBrief struct {
	Ref      string `json:"ref"`
	Platform string `json:"platform"`
	Signal   string `json:"signal"`
	// Quality names the limits of the data: sampled, truncated.
	Quality string `json:"quality,omitempty"`
	// Digest is a bounded summary of the data, which is untrusted text.
	Digest string `json:"digest"`
}

// Analysis is what the analyst answers.
type Analysis struct {
	Summary         string
	Hypotheses      []HypothesisDraft
	Recommendations []RecommendationDraft
	// Conflicts describes Evidence that contradicts itself.
	Conflicts []string
	Usage     TokenUsage
}

type HypothesisDraft struct {
	Ref         string
	Description string
	Layer       Layer
	Confidence  int
	// FindingRefs are the Refs of the Findings the hypothesis explains.
	FindingRefs []string
	Reasoning   string
	Limitations []string
}

type RecommendationDraft struct {
	HypothesisRef string
	Layer         Layer
	Description   string
	Severity      Severity
}

const (
	maxHypotheses      = 5
	maxRecommendations = 10
	maxTextLen         = 1000
	maxReasoningLen    = 2000
	maxDigestLen       = 1500
	// charsPerToken is a cautious estimate: real text averages about four.
	charsPerToken = 3
)

// estimateTokens is an upper-ish estimate of the tokens of an input.
func estimateTokens(in AnalysisInput) int {
	b, _ := json.Marshal(in)
	return len(b)/charsPerToken + 500 // instructions around the data
}

// fitBudget drops the digests of the largest Evidence until the input and the
// answer fit in the budget. It reports false when even that is not enough.
func fitBudget(in AnalysisInput, budget int) (AnalysisInput, bool) {
	for estimateTokens(in)+in.MaxOutputTokens > budget {
		largest := -1
		for i, e := range in.Evidence {
			if e.Digest != "" && (largest < 0 || len(e.Digest) > len(in.Evidence[largest].Digest)) {
				largest = i
			}
		}
		if largest < 0 {
			return in, false
		}
		in.Evidence[largest].Digest = ""
		in.Coverage = append(in.Coverage, fmt.Sprintf("the data of %s was left out to fit the token budget", in.Evidence[largest].Ref))
	}
	return in, true
}

// briefOf is the bounded, analyst-facing view of a piece of Evidence.
func briefOf(ref string, e Evidence) EvidenceBrief {
	var quality []string
	if e.Quality.Sampled {
		quality = append(quality, "sampled")
	}
	if e.Quality.Truncated {
		quality = append(quality, "truncated")
	}
	return EvidenceBrief{Ref: ref, Platform: e.Platform, Signal: e.Signal, Quality: strings.Join(quality, ", "), Digest: digestOf(e)}
}

func digestOf(e Evidence) string {
	var v any
	switch {
	case e.Platform == string(catalog.PlatformGrafana) && e.Signal == signalErrorLogRate:
		series := valuesByTime(e.Data)
		var total, first, last float64
		for i, x := range series {
			total += x
			if i < len(series)/3 {
				first += x
			}
			if i >= len(series)-len(series)/3 {
				last += x
			}
		}
		v = map[string]any{"points": len(series), "error_lines": total, "first_third": first, "last_third": last}
	case e.Platform == string(catalog.PlatformGrafana) && e.Signal == signalErrorLogs:
		v = map[string]any{"lines": len(e.Data), "top_messages": topLines(e.Data)}
	case e.Platform == string(catalog.PlatformGrafana) && e.Signal == signalAvailability:
		var down int
		for _, rec := range e.Data {
			if x, ok := floatOf(rec["value"]); ok && x == 0 {
				down++
			}
		}
		v = map[string]any{"samples": len(e.Data), "down_samples": down}
	default:
		v = e.Data
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return cut(string(b), maxDigestLen)
}

// topLines groups log lines that differ only by numbers and identifiers.
func topLines(rows []map[string]any) []map[string]any {
	type group struct {
		example string
		count   int
	}
	groups := map[string]*group{}
	var order []string
	for _, rec := range rows {
		line, _ := rec["line"].(string)
		if line == "" {
			continue
		}
		key := health.MessageKey(line)
		if g, ok := groups[key]; ok {
			g.count++
			continue
		}
		groups[key] = &group{example: line, count: 1}
		order = append(order, key)
	}
	var top []map[string]any
	for len(top) < 5 && len(order) > 0 {
		best := 0
		for i, k := range order {
			if groups[k].count > groups[order[best]].count {
				best = i
			}
		}
		g := groups[order[best]]
		top = append(top, map[string]any{"message": g.example, "count": g.count})
		order = append(order[:best], order[best+1:]...)
	}
	return top
}

func cut(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}

// interpretation is the validated part of an Analysis.
type interpretation struct {
	hypotheses      []Hypothesis
	recommendations []Recommendation
	dropped         []string
}

// interpret keeps only what is traceable: a Hypothesis must cite known
// Findings and a Recommendation a kept Hypothesis. Confidence never exceeds
// that of the Findings it rests on, and is lowered when coverage is degraded
// (ADR-0004). Nothing is invented to fill a gap.
func interpret(a Analysis, findings []Finding, refs map[string]string, evidence []Evidence, degraded bool, newID func() string) interpretation {
	byID := map[string]Finding{}
	for _, f := range findings {
		byID[f.ID] = f
	}
	sampled := map[string]bool{}
	for _, e := range evidence {
		if e.Quality.Sampled || e.Quality.Truncated {
			sampled[e.ID] = true
		}
	}

	var out interpretation
	hypByRef := map[string]Hypothesis{}
	for i, d := range a.Hypotheses {
		ref := d.Ref
		if ref == "" {
			ref = fmt.Sprintf("H%d", i+1)
		}
		description := strings.TrimSpace(d.Description)
		var ids []string
		ceiling := 0
		limitedByData := false
		for _, fr := range d.FindingRefs {
			id, ok := refs[fr]
			if !ok || slices.Contains(ids, id) {
				continue
			}
			ids = append(ids, id)
			ceiling = max(ceiling, byID[id].Confidence)
			for _, eid := range byID[id].EvidenceIDs {
				limitedByData = limitedByData || sampled[eid]
			}
		}
		switch {
		case len(out.hypotheses) >= maxHypotheses:
			out.dropped = append(out.dropped, ref+": more than the allowed hypotheses")
			continue
		case description == "":
			out.dropped = append(out.dropped, ref+": no description")
			continue
		case len(ids) == 0:
			out.dropped = append(out.dropped, ref+": it cites no known finding")
			continue
		case !validLayer(d.Layer):
			out.dropped = append(out.dropped, ref+": unknown layer")
			continue
		}
		h := Hypothesis{
			ID: newID(), Description: cut(description, maxTextLen), Layer: d.Layer, FindingIDs: ids,
			Reasoning:  cut(strings.TrimSpace(d.Reasoning), maxReasoningLen),
			Confidence: min(clamp(d.Confidence), ceiling),
		}
		for _, l := range d.Limitations {
			if l = strings.TrimSpace(l); l != "" {
				h.Limitations = append(h.Limitations, cut(l, maxTextLen))
			}
		}
		if limitedByData {
			h.Limitations = append(h.Limitations, "based on sampled or truncated data")
		}
		if degraded {
			h.Confidence = h.Confidence * 80 / 100
			h.Limitations = append(h.Limitations, "based on partial integration coverage")
		}
		hypByRef[ref] = h
		out.hypotheses = append(out.hypotheses, h)
	}
	// Ranked by confidence, the most likely first.
	sortByConfidence(out.hypotheses)

	for _, d := range a.Recommendations {
		h, ok := hypByRef[d.HypothesisRef]
		description := strings.TrimSpace(d.Description)
		switch {
		case len(out.recommendations) >= maxRecommendations:
			out.dropped = append(out.dropped, "a recommendation beyond the allowed number")
			continue
		case !ok || description == "":
			out.dropped = append(out.dropped, "a recommendation with no hypothesis or no description")
			continue
		}
		layer := d.Layer
		if !validLayer(layer) {
			layer = h.Layer
		}
		severity := d.Severity
		if !validSeverity(severity) {
			severity = SeverityWarning
		}
		out.recommendations = append(out.recommendations, Recommendation{
			ID: newID(), HypothesisID: h.ID, Layer: layer, Description: cut(description, maxTextLen),
			Severity: severity, Audience: audienceOf(layer), Confidence: h.Confidence,
		})
	}
	return out
}

func sortByConfidence(h []Hypothesis) {
	sort.SliceStable(h, func(i, j int) bool { return h[i].Confidence > h[j].Confidence })
}

func validLayer(l Layer) bool {
	return l == LayerApplication || l == LayerInfrastructure || l == LayerConfiguration
}

func validSeverity(s Severity) bool {
	return s == SeverityInfo || s == SeverityWarning || s == SeverityCritical
}

func clamp(n int) int { return min(max(n, 0), 100) }
