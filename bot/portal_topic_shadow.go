package bot

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type portalShadowQuestion struct {
	group string
	text  string
}

type portalShadowResult string

type portalShadowChoice struct {
	Result portalShadowResult
	Topic  string
}

const (
	shadowMain      portalShadowResult = "main"
	shadowBranch    portalShadowResult = "branch"
	shadowNew       portalShadowResult = "new"
	shadowUncertain portalShadowResult = "uncertain"
)

func (p *portalChat) enqueueTopicShadow(group, text string) {
	if p.shadow == nil {
		return
	}
	select {
	case p.shadow <- portalShadowQuestion{group: group, text: text}:
	default:
		// Shadow work has no effect on user queue admission or availability.
	}
}

func (p *portalChat) dispatchTopicShadow() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	counts := make(map[portalShadowResult]int)
	publish := func() {
		if len(counts) == 0 {
			return
		}
		slog.Info("Vicar topic classifier shadow comparison",
			"phaseOneMain", counts[shadowMain]+counts[shadowBranch]+counts[shadowNew]+counts[shadowUncertain],
			"candidateMain", counts[shadowMain], "candidateBranch", counts[shadowBranch],
			"candidateNew", counts[shadowNew], "uncertain", counts[shadowUncertain])
		clear(counts)
	}
	for {
		select {
		case <-p.ctx.Done():
			publish()
			return
		case <-ticker.C:
			publish()
		case question := <-p.shadow:
			ctx, cancel := context.WithTimeout(p.ctx, 150*time.Millisecond)
			topics, err := p.topics.load(ctx, question.group, time.Now())
			result := shadowUncertain
			if err == nil {
				result = classifyPortalTopic(ctx, question.text, topics).Result
			}
			cancel()
			counts[result]++
		}
	}
}

func classifyPortalTopic(ctx context.Context, question string, topics map[string]portalTopic) portalShadowChoice {
	features := portalTopicFeatures(question)
	if len(features) < 3 || len(topics) == 0 {
		return portalShadowChoice{Result: shadowUncertain}
	}
	var bestID string
	best, runnerUp := 0, 0
	for id, topic := range topics {
		if ctx.Err() != nil {
			return portalShadowChoice{Result: shadowUncertain}
		}
		// Use recent user questions as candidate context. Branch and main memory
		// stay separate from the independently versioned summarization process.
		seen := make(map[string]bool)
		for _, turn := range topic.Turns[max(0, len(topic.Turns)-3):] {
			for token := range portalTopicFeatures(turn.Question) {
				if features[token] {
					seen[token] = true
				}
			}
		}
		score := len(seen)
		if score > best {
			bestID, best, runnerUp = id, score, best
		} else if score > runnerUp {
			runnerUp = score
		}
	}
	switch {
	case ctx.Err() != nil:
		return portalShadowChoice{Result: shadowUncertain}
	case best == 0:
		return portalShadowChoice{Result: shadowNew}
	case best < 2 || best == runnerUp:
		return portalShadowChoice{Result: shadowUncertain}
	case bestID == portalMainTopic:
		return portalShadowChoice{Result: shadowMain, Topic: bestID}
	default:
		return portalShadowChoice{Result: shadowBranch, Topic: bestID}
	}
}

func portalTopicFeatures(text string) map[string]bool {
	features := make(map[string]bool)
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		var latin strings.Builder
		var previousHan rune
		flush := func() {
			text := latin.String()
			if utf8.RuneCountInString(text) >= 3 && !portalTopicStopWords[text] {
				features[text] = true
			}
			latin.Reset()
		}
		for _, r := range word {
			if unicode.Is(unicode.Han, r) {
				flush()
				if previousHan != 0 {
					features[string([]rune{previousHan, r})] = true
				}
				previousHan = r
			} else {
				previousHan = 0
				latin.WriteRune(r)
			}
		}
		flush()
	}
	return features
}

var portalTopicStopWords = map[string]bool{
	"the": true, "and": true, "what": true, "why": true, "how": true, "this": true,
	"that": true, "when": true, "for": true, "you": true, "does": true, "with": true,
}
