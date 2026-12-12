package bot

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/CoreMatch/Vicar-Armorial/community"
	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

type portalChat struct {
	bridge.Feature
	db      *sql.DB
	adapter bridge.Adapter
	groups  map[string]bridge.Group
	routes  map[string]string
	client  *http.Client
	ctx     context.Context
	cancel  context.CancelFunc
	slots   chan struct{}
	wake    chan struct{}
	wg      sync.WaitGroup
	topics  portalTopics
}

func withPortalChat(register bridge.FeatureRegistrar, routes map[string]string) bridge.FeatureRegistrar {
	return func(deps bridge.Dependencies) (bridge.Feature, error) {
		if _, err := deps.DB.Exec(portalQueueSchema); err != nil {
			return nil, err
		}
		feature, err := register(deps)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(context.Background())
		portal := &portalChat{
			Feature: feature, db: deps.DB, adapter: deps.Adapter, groups: deps.Groups, routes: routes,
			client: bridgeapi.Client(125 * time.Second), ctx: ctx, cancel: cancel, slots: make(chan struct{}, 4),
			wake: make(chan struct{}, 1),
		}
		portal.wg.Go(portal.dispatch)
		portal.notifyQueue()
		return portal, nil
	}
}

func (p *portalChat) AdmitMention(event bridge.Event, destination, text string) {
	text = bridge.PlainText(text)
	if p.routes[destination] == "" || text == "" || (event.Quoted && community.IsCommand(text, true)) {
		return
	}
	if err := p.enqueue(event, destination, text); err != nil {
		if p.ctx.Err() == nil {
			slog.Warn("Could not queue Portal Chat question", "error", err)
			p.reply(event, portalHint{
				zh: "暂时无法将问题加入队列，请稍后重新发送。",
				en: "The queue is temporarily unavailable. Please resend your question shortly.",
			}.text(p.groups[destination].Locale))
		}
		return
	}
	p.notifyQueue()
}

func (p *portalChat) process(job portalJob) error {
	if err := p.answerJob(job); err != nil {
		return err
	}
	return p.finishJob(job.id)
}

func (p *portalChat) answerJob(job portalJob) error {
	answer := job.answer
	turn := portalTurn{id: job.id}
	generated := false
	if answer == "" {
		endpoint, locale := p.routes[job.destination], p.groups[job.destination].Locale
		question, followup := portalQuestion(job.text)
		turn.question = question
		var topic *portalTopic
		var hint *portalHint
		switch {
		case endpoint == "":
			hint = &portalUnavailable
		case question == "":
			hint = &portalMissingQuestion
		default:
			topic, hint = p.topics.begin(job.event, job.id, followup, time.Now())
		}
		if hint != nil {
			answer = hint.text(locale)
		} else {
			var history []portalTurn
			if topic != nil {
				history = topic.turns
				defer func() { p.topics.finish(topic, job.id, turn, time.Now()) }()
			}
			var err error
			answer, err = p.ask(endpoint, job.id, question, locale, history)
			if p.ctx.Err() != nil {
				return p.ctx.Err()
			}
			if err != nil {
				slog.Warn("Portal Chat request failed", "error", err)
				answer = portalUnavailable.text(locale)
			} else {
				generated = true
			}
		}
		if _, err := p.db.ExecContext(p.ctx, "UPDATE portal_queue SET answer=? WHERE id=?", answer, job.id); err != nil {
			return err
		}
	}
	if result, reference := p.reply(job.event, answer); result.Status == "delivered" && generated {
		turn.answer, turn.reference = answer, reference
	}
	return nil
}

var portalUnavailable = portalHint{
	zh: "Samuel Portal Chat 暂时无法回答，请稍后再试。",
	en: "Samuel Portal Chat is temporarily unavailable. Please try again shortly.",
}

func (h portalHint) text(locale string) string {
	if locale == "en" {
		return h.en
	}
	return h.zh
}

func (p *portalChat) reply(event bridge.Event, answer string) (bridge.Delivery, string) {
	var result bridge.Delivery
	var reference string
	if adapter, ok := p.adapter.(interface {
		SendReferencedReply(context.Context, bridge.Event, string) (bridge.Delivery, string)
	}); ok {
		result, reference = adapter.SendReferencedReply(p.ctx, event, answer)
	} else {
		result = p.adapter.Send(p.ctx, event.Group, answer, event.ID)
	}
	if result.Status != "delivered" && p.ctx.Err() == nil {
		slog.Warn("Portal Chat reply delivery failed", "status", result.Status, "code", result.Code)
	}
	return result, reference
}

func (p *portalChat) Cleanup(now time.Time) error {
	p.topics.mu.Lock()
	p.topics.prune(now)
	p.topics.mu.Unlock()
	if _, err := p.db.Exec("DELETE FROM portal_mention WHERE admitted<=?", now.Add(-24*time.Hour).UnixMilli()); err != nil {
		return err
	}
	if _, err := p.db.Exec("DELETE FROM portal_queue WHERE finished<=?", now.Add(-24*time.Hour).UnixMilli()); err != nil {
		return err
	}
	return p.Feature.Cleanup(now)
}

func (p *portalChat) Close() {
	p.cancel()
	p.wg.Wait()
	p.Feature.Close()
}

const portalDeepReasoningKeywords = `深[度入](?:思考|分析|推理)|仔[细細]思考|(?:详细|詳細)推理|\b(?:deep[\s-]+(?:thinking|reasoning|analysis)|think\s+(?:deeply|carefully))\b`

var (
	portalDeepReasoning     = regexp.MustCompile(`(?i)(?:` + portalDeepReasoningKeywords + `)`)
	portalSkipDeepReasoning = regexp.MustCompile(`(?i)(?:不需要|不要|不用|不必|无需|無需|\b(?:no|skip|do not|don't)\b)\s*(?:` + portalDeepReasoningKeywords + `)`)
)

func portalReasoningEffort(question string) string {
	if portalDeepReasoning.MatchString(question) && !portalSkipDeepReasoning.MatchString(question) {
		return "high"
	}
	return "low"
}

func (p *portalChat) ask(endpoint, id, question, locale string, history []portalTurn) (string, error) {
	type part struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type message struct {
		ID    string `json:"id"`
		Role  string `json:"role"`
		Parts []part `json:"parts"`
	}
	textMessage := func(id, role, text string) message {
		return message{ID: id, Role: role, Parts: []part{{Type: "text", Text: text}}}
	}
	messages := make([]message, 0, 2*len(history)+1)
	for _, turn := range history {
		messages = append(messages, textMessage(turn.id, "user", turn.question),
			textMessage(turn.id+":reply", "assistant", turn.answer))
	}
	messages = append(messages, textMessage(id, "user", question))
	body, err := json.Marshal(struct {
		Messages        []message `json:"messages"`
		ReasoningEffort string    `json:"reasoningEffort"`
	}{Messages: messages, ReasoningEffort: portalReasoningEffort(question)})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(p.ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("could not create Portal Chat request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Language", locale)
	res, err := p.client.Do(req)
	if err != nil {
		return "", errors.New("Portal Chat connection failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return "", fmt.Errorf("unexpected Portal Chat response (HTTP %d)", res.StatusCode)
	}
	return portalAnswer(res.Body)
}

func portalAnswer(body io.Reader) (string, error) {
	scanner := bufio.NewScanner(io.LimitReader(body, 1<<20))
	var answer strings.Builder
	for scanner.Scan() {
		line, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			text := strings.Map(func(r rune) rune {
				switch {
				case r == '<':
					return '＜'
				case r == '\n':
					return r
				case unicode.IsControl(r):
					return ' '
				default:
					return r
				}
			}, strings.TrimSpace(answer.String()))
			if runes := []rune(text); len(runes) > 500 {
				text = string(runes[:499]) + "…"
			}
			if text = bridge.PlainText(text); text != "" {
				return text, nil
			}
			break
		}
		var chunk struct {
			Type         string `json:"type"`
			Delta        string `json:"delta"`
			FinishReason string `json:"finishReason"`
		}
		if json.Unmarshal([]byte(line), &chunk) != nil || chunk.Type == "error" || chunk.Type == "abort" || chunk.FinishReason == "error" {
			return "", errors.New("Portal Chat generation failed")
		}
		if chunk.Type == "text-delta" {
			answer.WriteString(chunk.Delta)
		}
	}
	return "", errors.New("Portal Chat did not return a complete answer")
}
