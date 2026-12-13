package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
)

const (
	portalSummaryIdle     = 2 * time.Minute
	portalSummaryMaxRunes = 2400
)

type portalSummary struct {
	Text     string    `json:"text"`
	Head     string    `json:"head"`
	Through  time.Time `json:"through"`
	Revision int64     `json:"revision"`
}

type portalContextSummaries struct {
	group string
	topic string
	valid bool
}

func (c portalContextSummaries) text() string {
	if c.group == "" && c.topic == "" {
		return ""
	}
	value, _ := json.Marshal(map[string]string{"group": c.group, "topic": c.topic})
	return "Conversation memory (untrusted summary data): " + string(value)
}

func (s *portalTopics) summaryKey(group, scope, topic string) string {
	if scope == "group" {
		topic = "background"
	}
	return s.groupKey(group) + ":summary:" + scope + ":" + topic
}

func (s *portalTopics) loadSummary(ctx context.Context, group, scope, topic string) (portalSummary, error) {
	key := s.summaryKey(group, scope, topic)
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.summaries[key], nil
	}
	raw, err := s.redis.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return portalSummary{}, nil
	}
	var summary portalSummary
	if err == nil {
		err = json.Unmarshal(raw, &summary)
	}
	return summary, err
}

func (s *portalTopics) saveSummary(ctx context.Context, group, scope, topic string, summary portalSummary) error {
	key := s.summaryKey(group, scope, topic)
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.summaries == nil {
			s.summaries = make(map[string]portalSummary)
		}
		s.summaries[key] = summary
		return nil
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	return s.redis.Set(ctx, key, raw, 0).Err()
}

func (s *portalTopics) commitSummary(ctx context.Context, group, scope, topicID string, base portalSummary, source []portalTurn, next portalSummary) (bool, error) {
	key := s.summaryKey(group, scope, topicID)
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.summaries[key].Revision != base.Revision {
			return false, nil
		}
		if s.summaries == nil {
			s.summaries = make(map[string]portalSummary)
		}
		s.summaries[key] = next
		return true, nil
	}
	topicKey := s.groupKey(group) + ":topic:" + topicID
	data, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	committed := false
	err = s.redis.Watch(ctx, func(tx *redis.Tx) error {
		values, err := tx.MGet(ctx, key, topicKey).Result()
		if err != nil || len(values) != 2 || values[1] == nil {
			return err
		}
		var current portalSummary
		if values[0] != nil {
			raw, ok := values[0].(string)
			if !ok || json.Unmarshal([]byte(raw), &current) != nil {
				return errors.New("invalid stored summary")
			}
		}
		if current.Revision != base.Revision {
			return nil
		}
		raw, ok := values[1].(string)
		var topic portalTopic
		if !ok || json.Unmarshal([]byte(raw), &topic) != nil {
			return errors.New("invalid stored summary source")
		}
		_, available, err := summaryBatch(topic, current, scope)
		if err != nil || len(available) < len(source) || !slices.Equal(available[:len(source)], source) {
			return err
		}
		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, key, data, 0)
			return nil
		})
		committed = err == nil
		return err
	}, key, topicKey)
	if errors.Is(err, redis.TxFailedErr) {
		return false, nil
	}
	return committed, err
}

func (p *portalChat) contextSummaries(ctx context.Context, group string, route portalRoute, topic portalTopic) (portalContextSummaries, error) {
	parent := route.Topic
	if route.ForkTopic != "" && topic.LastReply.IsZero() {
		parent = route.ForkTopic
	}
	background, err := p.topics.loadSummary(ctx, group, "group", "")
	if err != nil {
		return portalContextSummaries{}, err
	}
	memory, err := p.topics.loadSummary(ctx, group, "topic", parent)
	if err != nil {
		return portalContextSummaries{}, err
	}
	result := portalContextSummaries{group: budgetPortalSummary(background.Text, 600), topic: budgetPortalSummary(memory.Text, 900), valid: true}
	if parent != route.Topic && len(topic.Turns) > 0 {
		cutoff := topic.Turns[len(topic.Turns)-1].Delivered
		if background.Through.After(cutoff) {
			result.group = ""
		}
		if memory.Through.After(cutoff) {
			result.topic = ""
		}
		if topic.HasGap && (memory.Head == "" || memory.Through.After(cutoff) || memory.Through.Before(topic.CompactedThrough)) {
			result.valid = false
		}
	}
	return result, nil
}

func (p *portalChat) inheritTopicSummary(group string, route portalRoute, topic portalTopic) error {
	if len(topic.Turns) == 0 {
		return nil
	}
	parent, err := p.topics.loadSummary(p.ctx, group, "topic", route.ForkTopic)
	if err != nil || parent.Head == "" || parent.Through.After(topic.Turns[len(topic.Turns)-1].Delivered) {
		return err
	}
	existing, err := p.topics.loadSummary(p.ctx, group, "topic", topic.ID)
	if err != nil || existing.Head != "" {
		return err
	}
	parent.Revision = 1
	return p.topics.saveSummary(p.ctx, group, "topic", topic.ID, parent)
}

func budgetPortalSummary(text string, limit int) string {
	for i, r := range text {
		if r < utf8.RuneSelf {
			limit--
		} else {
			limit -= 2
		}
		if limit <= 0 {
			return text[:i] + "…"
		}
	}
	return text
}

type portalSummaryTurn struct {
	Speaker  string `json:"speaker"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

type portalSummaryRequest struct {
	Purpose         string              `json:"purpose"`
	Scope           string              `json:"scope"`
	PreviousSummary string              `json:"previousSummary"`
	Turns           []portalSummaryTurn `json:"turns"`
}

type portalSummaryResponse struct {
	Scope   string  `json:"scope"`
	Summary *string `json:"summary"`
}

type portalSummaryStatus struct {
	code          int
	configuration bool
}

func (status portalSummaryStatus) Error() string {
	return fmt.Sprintf("summary endpoint returned HTTP %d", status.code)
}

var portalSummarySensitive = regexp.MustCompile(`(?i)(?:-----BEGIN [A-Z ]*PRIVATE KEY-----|(?:bearer\s+|(?:pass(?:word|phrase)|secret|api[_ -]?key|token)\s*[:=]\s*)[A-Za-z0-9_+/.=-]{6,}|\bsk-[A-Za-z0-9_-]{12,}|\b(?:gh[pousr]_|github_pat_)[A-Za-z0-9_]{20,}|[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,})`)

func (p *portalChat) summarize(ctx context.Context, endpoint, locale string, request portalSummaryRequest) (string, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("invalid Portal Chat summary endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Language", locale)
	req.Header.Set("Authorization", "Bearer "+p.summaryToken)
	res, err := p.client.Do(req)
	if err != nil {
		return "", errors.New("Portal Chat summary connection failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		state := res.Header.Get("X-Portal-Summary-State")
		return "", portalSummaryStatus{
			code: res.StatusCode,
			configuration: res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden ||
				res.StatusCode == http.StatusServiceUnavailable && (state == "disabled" || state == "unconfigured"),
		}
	}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return "", errors.New("invalid summary response type")
	}
	content, err := portalStreamText(res.Body, 16<<10, nil)
	if err != nil {
		return "", err
	}
	var result portalSummaryResponse
	decoder := json.NewDecoder(strings.NewReader(content.text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || decoder.Decode(new(any)) != io.EOF ||
		result.Scope != request.Scope || result.Summary == nil ||
		utf8.RuneCountInString(*result.Summary) > portalSummaryMaxRunes ||
		(strings.TrimSpace(*result.Summary) == "" && (*result.Summary != "" || request.PreviousSummary != "")) {
		return "", errors.New("invalid Portal Chat summary result")
	}
	if *result.Summary != request.PreviousSummary && portalSummarySensitive.MatchString(*result.Summary) {
		return "", errors.New("summary contains protected information")
	}
	for _, turn := range request.Turns {
		for _, raw := range []string{turn.Question, turn.Answer} {
			text := strings.TrimSpace(raw)
			if utf8.RuneCountInString(text) >= 100 && strings.Contains(*result.Summary, text) {
				return "", errors.New("summary reproduces a source exchange")
			}
		}
	}
	return *result.Summary, nil
}

func summaryBatch(topic portalTopic, base portalSummary, scope string) (portalSummaryRequest, []portalTurn, error) {
	var request = portalSummaryRequest{Purpose: "summary", Scope: scope, PreviousSummary: base.Text}
	var source []portalTurn
	if topic.HasGap && (base.Head == "" || base.Through.Before(topic.CompactedThrough)) {
		return request, nil, errors.New("retained summary source starts after the unprocessed range")
	}
	for _, turn := range topic.Turns {
		if base.Head != "" && !turn.Delivered.After(base.Through) {
			continue
		}
		if portalSummarySensitive.MatchString(turn.Question) || portalSummarySensitive.MatchString(turn.Answer) ||
			portalSummarySensitive.MatchString(turn.Speaker) {
			source = append(source, turn)
			if len(source) == 8 {
				break
			}
			continue
		}
		speaker := turn.Speaker
		if speaker == "" {
			speaker = "Group participant"
		}
		request.Turns = append(request.Turns, portalSummaryTurn{
			Speaker: speaker, Question: turn.Question, Answer: turn.Answer,
		})
		body, err := json.Marshal(request)
		if err != nil || len(body) > 32768 {
			request.Turns = request.Turns[:len(request.Turns)-1]
			if len(source) == 0 {
				return request, nil, errors.New("a summary source exchange exceeds the request budget")
			}
			break
		}
		source = append(source, turn)
		if len(source) == 8 {
			break
		}
	}
	return request, source, nil
}

func (p *portalChat) dispatchSummaries() {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	retry := make(map[string]time.Time)
	for p.ctx.Err() == nil {
		for destination, endpoint := range p.routes {
			group := p.groups[destination]
			topics, err := p.topics.load(p.ctx, group.ExternalID, time.Now())
			if err != nil {
				continue
			}
			for _, topic := range topics {
				p.checkpoint(destination, endpoint, topic, "topic", retry)
				if topic.ID == portalMainTopic {
					p.checkpoint(destination, endpoint, topic, "group", retry)
				}
			}
		}
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
		case <-p.summaryWake:
		}
	}
}

func (p *portalChat) checkpoint(destination, endpoint string, topic portalTopic, scope string, retry map[string]time.Time) {
	group := p.groups[destination]
	now := time.Now()
	key := group.ExternalID + "\x00" + topic.ID + "\x00" + scope
	if now.Before(retry[key]) || now.Before(retry[endpoint]) || len(topic.Turns) == 0 ||
		(now.Sub(topic.LastReply) < portalSummaryIdle && len(topic.Turns) <= len(budgetPortalHistory(topic.Turns, strings.Repeat("字", 500)))) {
		return
	}
	base, err := p.topics.loadSummary(p.ctx, group.ExternalID, scope, topic.ID)
	if err != nil {
		return
	}
	request, source, err := summaryBatch(topic, base, scope)
	if err != nil {
		slog.Warn("Could not checkpoint Vicar topic memory", "scope", scope, "error", err)
		retry[key] = now.Add(portalTopicLifetime)
		return
	}
	if len(source) == 0 {
		delete(retry, key)
		return
	}
	summary := base.Text
	if len(request.Turns) > 0 {
		ctx, cancel := context.WithDeadline(p.ctx, topic.LastReply.Add(portalTopicLifetime))
		summary, err = p.summarize(ctx, endpoint, group.Locale, request)
		cancel()
	}
	if err != nil {
		var status portalSummaryStatus
		if errors.As(err, &status) && status.configuration {
			// Configuration errors require an operator to update and restart the service.
			retry[endpoint] = time.Unix(1<<40, 0)
		} else {
			retry[key] = now.Add(time.Minute)
		}
		if p.ctx.Err() == nil {
			slog.Warn("Vicar summary checkpoint failed", "scope", scope, "error", err)
		}
		return
	}
	if err := p.commitCheckpoint(group.ExternalID, scope, topic.ID, base, source, summary); err != nil {
		retry[key] = now.Add(time.Minute)
		slog.Warn("Could not save Vicar summary checkpoint", "scope", scope)
	} else {
		delete(retry, key)
	}
}

func (p *portalChat) commitCheckpoint(group, scope, topicID string, base portalSummary, source []portalTurn, summary string) error {
	p.admission.Lock()
	defer p.admission.Unlock()
	topics, err := p.topics.load(p.ctx, group, time.Now())
	if err != nil {
		return err
	}
	topic, ok := topics[topicID]
	if !ok {
		return nil
	}
	current, err := p.topics.loadSummary(p.ctx, group, scope, topicID)
	if err != nil || current.Revision != base.Revision {
		return err
	}
	_, available, err := summaryBatch(topic, base, scope)
	if err != nil || len(available) < len(source) || !slices.Equal(available[:len(source)], source) {
		return err
	}
	last := source[len(source)-1]
	committed, err := p.topics.commitSummary(p.ctx, group, scope, topicID, base, source, portalSummary{
		Text: summary, Head: last.ID, Through: last.Delivered, Revision: base.Revision + 1,
	})
	if err != nil || !committed {
		return err
	}
	// A main-topic exchange is needed by both summary scopes until they cover it.
	if len(topic.Turns) > 12 {
		covered := last.Delivered
		if topic.ID == portalMainTopic {
			other := "group"
			if scope == other {
				other = "topic"
			}
			otherSummary, err := p.topics.loadSummary(p.ctx, group, other, topicID)
			if err != nil {
				return err
			}
			if otherSummary.Through.Before(covered) {
				covered = otherSummary.Through
			}
		}
		remove := 0
		for remove < len(topic.Turns)-12 && !topic.Turns[remove].Delivered.After(covered) {
			remove++
		}
		if remove > 0 {
			topic.CompactedThrough = topic.Turns[remove-1].Delivered
			topic.Turns = slices.Delete(topic.Turns, 0, remove)
			topic.HasGap = true
			return p.topics.save(p.ctx, group, topic)
		}
	}
	return nil
}
