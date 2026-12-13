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
	"unicode/utf8"

	"github.com/CoreMatch/Vicar-Armorial/community"
	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
	"github.com/redis/go-redis/v9"
)

type portalChat struct {
	bridge.Feature
	db           *sql.DB
	adapter      bridge.Adapter
	groups       map[string]bridge.Group
	routes       map[string]string
	client       *http.Client
	ctx          context.Context
	cancel       context.CancelFunc
	slots        chan struct{}
	wake         chan struct{}
	wg           sync.WaitGroup
	topics       portalTopics
	admission    sync.Mutex
	summaryToken string
	summaryWake  chan struct{}
	shadow       chan portalShadowQuestion
}

type portalSettings struct {
	redis        *redis.Options
	summaryToken string
	shadow       bool
}

func withPortalChat(register bridge.FeatureRegistrar, routes map[string]string, settings portalSettings) bridge.FeatureRegistrar {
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
			wake: make(chan struct{}, 1), summaryToken: settings.summaryToken, summaryWake: make(chan struct{}, 1),
		}
		if settings.redis != nil {
			portal.topics.redis = redis.NewClient(settings.redis)
			portal.topics.key = "vicar:portal:v1:" + bridgeapi.Fingerprint(deps.Adapter.Name()+"\x00"+deps.Adapter.Instance())
		}
		if adapter, ok := deps.Adapter.(portalPageAdapter); ok {
			if _, err := deps.DB.Exec(portalPagesSchema); err != nil {
				cancel()
				if portal.topics.redis != nil {
					_ = portal.topics.redis.Close()
				}
				feature.Close()
				return nil, err
			}
			adapter.SetPortalPageHandler(func(ctx context.Context, group, event, token string) (int, func(context.Context)) {
				return portal.preparePortalPage(adapter, ctx, group, event, token)
			})
		}
		portal.wg.Go(portal.dispatch)
		if portal.summaryToken != "" {
			portal.wg.Go(portal.dispatchSummaries)
		}
		if settings.shadow {
			portal.shadow = make(chan portalShadowQuestion, 32)
			portal.wg.Go(portal.dispatchTopicShadow)
		}
		portal.notifyQueue()
		return portal, nil
	}
}

func (p *portalChat) AdmitMention(event bridge.Event, destination, text string) {
	text = bridge.PlainText(text)
	if p.routes[destination] == "" || text == "" || strings.Contains(text, "\n") ||
		(event.Quoted && community.IsCommand(text, true)) {
		return
	}
	if err := p.enqueue(event, destination, text); err != nil {
		if p.ctx.Err() == nil {
			slog.Warn("Could not queue Portal Chat question", "error", err)
			p.reply(event, portalHint{
				zh: "暂时无法将问题加入队列，请稍后重新发送。",
				en: "The queue is temporarily unavailable. Please resend your question shortly.",
			}.text(p.groups[destination].Locale), 1)
		}
		return
	}
	p.notifyQueue()
}

func (p *portalChat) process(job portalJob) error {
	if job.delivery == "sending" {
		// A previous process started delivery without persisting the outcome.
		return p.finishJob(job.id)
	}
	var route portalRoute
	if job.route != "" {
		if err := json.Unmarshal([]byte(job.route), &route); err != nil {
			return err
		}
	}
	question, mode := portalQuestion(job.text)
	if job.route == "" && question != "" {
		if job.event.Quoted || mode != ordinaryQuestion {
			route.Hint = "missing-context"
		} else {
			// Legacy pending requests with no established route can open the main topic.
			route.Topic = portalMainTopic
		}
	}
	if job.answer == "" && !route.ChangeName && route.Hint == "" {
		fallback := route.Speaker
		if fallback == "" && route.AccountLookup != "" && !p.hasPreferredName(job.event.Group, job.event.Sender) {
			fallback = p.characterName(route.AccountLookup)
		}
		speaker, err := p.speaker(p.ctx, job.event.Group, job.event.Sender, fallback)
		if err != nil {
			return err
		}
		route.Speaker = speaker
		route.AccountLookup = ""
	}
	if job.delivery != "delivered" {
		if err := p.deliverJob(&job, &route, question); err != nil {
			return err
		}
	}
	if job.delivery == "delivered" && job.generated {
		if err := p.remember(job, route, question); err != nil {
			return err
		}
	}
	return p.finishJob(job.id)
}

func (p *portalChat) deliverJob(job *portalJob, route *portalRoute, question string) error {
	sequence := 1
	var reference string
	var deliveryStarted time.Time
	pages, paginates := p.adapter.(portalPageAdapter)
	var pending []string
	markSending := func() error {
		_, err := p.db.ExecContext(p.ctx, "UPDATE portal_queue_state SET delivery='sending' WHERE id=?", job.id)
		return err
	}
	sendSection := func(section string) error {
		if sequence == 1 {
			if err := markSending(); err != nil {
				return err
			}
			deliveryStarted = time.Now()
		}
		for _, text := range portalReplySegments(section) {
			result, ref := p.reply(job.event, text, sequence)
			for retries := 0; retries < 3 && result.Status == "retry" && p.ctx.Err() == nil; retries++ {
				timer := time.NewTimer(max(time.Second, result.RetryAfter))
				select {
				case <-timer.C:
					result, ref = p.reply(job.event, text, sequence)
				case <-p.ctx.Done():
					timer.Stop()
					return p.ctx.Err()
				}
			}
			if result.Status != "delivered" {
				return fmt.Errorf("PyBot reply part %d: %s", sequence, result.Code)
			}
			sequence++
			reference = ref
		}
		return nil
	}
	if job.answer == "" && route.Experiment == nil {
		endpoint, locale := p.routes[job.destination], p.groups[job.destination].Locale
		job.answer = portalUnavailable.text(locale)
		if hint, ok := portalRouteHints[route.Hint]; ok {
			job.answer = hint.text(locale)
		} else if route.ChangeName {
			if _, err := p.speaker(p.ctx, job.event.Group, job.event.Sender, ""); err != nil {
				return err
			}
			if err := p.setSpeaker(job.event.Group, job.event.Sender, route.Speaker); err != nil {
				return err
			}
			hint := portalNameSet
			if route.Speaker == "" {
				hint = portalNameCleared
			}
			job.answer = hint.text(locale)
		} else if endpoint != "" && route.Topic != "" {
			topics, err := p.topics.load(p.ctx, job.event.Group, time.Now())
			if err != nil {
				return err
			}
			topic, ok := portalContext(topics, *route)
			summaries, err := p.contextSummaries(p.ctx, job.event.Group, *route, topic)
			if err != nil {
				return err
			}
			if !ok || !summaries.valid {
				job.answer = portalMissingContext.text(locale)
			} else {
				var deliveryErr error
				onEscalation := func(reasoning string) error {
					// Record delivery before sending anything visible, so a restart cannot replay the notices.
					deliveryErr = markSending()
					if deliveryErr != nil {
						return deliveryErr
					}
					if reasoning := bridge.PlainText(limitPortalReply(cleanPortalReply(reasoning))); reasoning != "" {
						p.reply(job.event, reasoning, sequence)
						sequence++
					}
					p.reply(job.event, "escalate_model called", sequence)
					sequence++
					return nil
				}
				progress := func(section string) error {
					if paginates {
						if sequence > 2 || len(pending) > 0 || len(section) > portalPageBytes {
							pending = append(pending, section)
							return nil
						}
						if sequence == 1 {
							deliveryErr = markSending()
							if deliveryErr != nil {
								return deliveryErr
							}
							deliveryStarted = time.Now()
						}
						reference, deliveryErr = sendPortalPagePart(p.ctx, pages, job.event.Group, job.event.ID, false, sequence, section, "", locale)
						sequence++
						return deliveryErr
					}
					deliveryErr = sendSection(section)
					return deliveryErr
				}
				answer, err := p.ask(endpoint, job.id, question, locale, route.Speaker, job.event.Sender, topic.Turns, summaries, onEscalation, progress)
				switch {
				case deliveryErr != nil:
					return deliveryErr
				case err == nil:
					job.answer, job.generated = answer.text, answer.text != ""
					route.RouteDebug, route.Experiment = answer.debug, answer.experiment
					route.Process, route.ShowRounds = answer.process, answer.showRoundsInGroup
				case p.ctx.Err() != nil:
					return p.ctx.Err()
				default:
					slog.Warn("Portal Chat request failed", "error", err)
				}
			}
		}
		if err := p.prepareReply(*job, *route); err != nil {
			return err
		}
	}
	if route.Experiment == nil {
		// The Portal decides whether the process may be shown in a group. A
		// missing flag sends the answer only.
		if route.Process != nil && route.ShowRounds {
			locale := p.groups[job.destination].Locale
			for _, section := range route.Process.sections("", locale) {
				if err := sendSection(section); err != nil {
					return err
				}
			}
		}
		if sequence == 1 {
			if err := markSending(); err != nil {
				return err
			}
		}
		result, ref := p.reply(job.event, portalReplyText(job.answer, route.RouteDebug), sequence)
		if result.Status != "delivered" {
			return nil
		}
		reference = ref
	} else {
		locale := p.groups[job.destination].Locale
		sections := append(pending, route.Experiment.sections(job.answer, locale)...)
		if paginates && len(sections) > 0 {
			if sequence == 1 {
				if err := markSending(); err != nil {
					return err
				}
				deliveryStarted = time.Now()
			}
			ref, err := p.openPortalPages(p.ctx, pages, job.event, sequence, strings.Join(sections, "\n\n"), locale)
			if err != nil {
				return err
			}
			if ref != "" {
				reference = ref
			}
		} else {
			for _, section := range sections {
				if err := sendSection(section); err != nil {
					return err
				}
			}
		}
		if !deliveryStarted.IsZero() && len(route.Experiment.Diagnostics) > 0 {
			slog.Debug("Portal PyBot reply delivered", "parts", sequence-1, "elapsed_ms", time.Since(deliveryStarted).Milliseconds())
		}
	}
	job.delivery, job.replyRef, job.delivered = "delivered", reference, time.Now().UnixNano()
	// Record provider acceptance even when a graceful shutdown begins mid-send.
	receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), 2*time.Second)
	defer cancel()
	_, err := p.db.ExecContext(receiptCtx, "UPDATE portal_queue_state SET delivery=?, reference=?, delivered=? WHERE id=?",
		job.delivery, job.replyRef, job.delivered, job.id)
	return err
}

func (p *portalChat) prepareReply(job portalJob, route portalRoute) error {
	encoded, err := json.Marshal(route)
	if err != nil {
		return err
	}
	tx, err := p.db.BeginTx(p.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(p.ctx, "UPDATE portal_queue SET answer=? WHERE id=?", job.answer, job.id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(p.ctx, "UPDATE portal_queue_state SET generated=?, route=? WHERE id=?", job.generated, encoded, job.id); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *portalChat) remember(job portalJob, route portalRoute, question string) error {
	if route.Topic == "" || question == "" {
		return nil
	}
	now, delivered := time.Now(), time.Unix(0, job.delivered)
	if !delivered.Add(portalTopicLifetime).After(now) {
		return nil
	}
	p.admission.Lock()
	defer p.admission.Unlock()
	topics, err := p.topics.load(p.ctx, job.event.Group, now)
	if err != nil {
		return err
	}
	topic, ok := portalContext(topics, route)
	if !ok {
		// A new generation of the same main topic must not receive an old reply.
		return nil
	}
	if route.ForkTopic != "" && topic.LastReply.IsZero() {
		if err := p.inheritTopicSummary(job.event.Group, route, topic); err != nil {
			return err
		}
	}
	if !topic.add(portalTurn{
		ID: job.id, Speaker: route.Speaker, Question: question, Answer: job.answer, Reference: job.replyRef,
		QuoteHash: bridgeapi.Fingerprint(portalReplyText(job.answer, route.RouteDebug)), Sender: job.event.Sender,
	}, job.event.Sender, delivered) {
		return nil
	}
	if err := p.topics.save(p.ctx, job.event.Group, topic); err != nil {
		return err
	}
	select {
	case p.summaryWake <- struct{}{}:
	default:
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

func (p *portalChat) reply(event bridge.Event, answer string, sequence int) (bridge.Delivery, string) {
	var result bridge.Delivery
	var reference string
	if adapter, ok := p.adapter.(interface {
		SendSequencedReply(context.Context, bridge.Event, string, int) (bridge.Delivery, string)
	}); ok {
		result, reference = adapter.SendSequencedReply(p.ctx, event, answer, sequence)
	} else if adapter, ok := p.adapter.(interface {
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
	p.topics.prune(now)
	if err := p.expireQueue(now); err != nil {
		return err
	}
	if _, ok := p.adapter.(portalPageAdapter); ok {
		if _, err := p.db.ExecContext(p.ctx, "DELETE FROM portal_reply_pages WHERE expires<=? AND lease_until<=?", now.UnixMilli(), now.UnixMilli()); err != nil {
			return err
		}
		if _, err := p.db.ExecContext(p.ctx, "DELETE FROM portal_reply_clicks WHERE expires<=?", now.UnixMilli()); err != nil {
			return err
		}
	}
	return p.Feature.Cleanup(now)
}

func (p *portalChat) Close() {
	p.cancel()
	p.wg.Wait()
	if p.topics.redis != nil {
		_ = p.topics.redis.Close()
	}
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

func (p *portalChat) ask(endpoint, id, question, locale, speaker, sender string, history []portalTurn, summaries portalContextSummaries, onEscalation, progress func(string) error) (portalChatReply, error) {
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
	memory := summaries.text()
	history = budgetPortalHistory(history, question+memory)
	messages := make([]message, 0, 2*len(history)+2)
	if memory != "" {
		messages = append(messages, textMessage(id+":memory", "assistant", memory))
	}
	if speaker != "" && len(messages)+2*len(history) < 19 {
		name, _ := json.Marshal(speaker)
		messages = append(messages, textMessage(id+":speaker", "assistant", "Current speaker label: "+string(name)))
	}
	for _, turn := range history {
		text := turn.Question
		if turn.Speaker != "" && (sender == "" || turn.Sender != sender) {
			text = fmt.Sprintf("[%s] %s", turn.Speaker, text)
		}
		messages = append(messages, textMessage(turn.ID, "user", text),
			textMessage(turn.ID+":reply", "assistant", turn.Answer))
	}
	messages = append(messages, textMessage(id, "user", question))
	body, err := json.Marshal(struct {
		Messages              []message `json:"messages"`
		ReasoningEffort       string    `json:"reasoningEffort"`
		StreamPyBotEscalation bool      `json:"streamPyBotEscalation"`
	}{Messages: messages, ReasoningEffort: portalReasoningEffort(question), StreamPyBotEscalation: true})
	if err != nil {
		return portalChatReply{}, err
	}
	ctx, cancel := context.WithCancel(p.ctx)
	defer cancel()
	client := *p.client
	deadline := client.Timeout
	client.Timeout = 0
	var timeout *time.Timer
	if deadline > 0 {
		timeout = time.AfterFunc(deadline, cancel)
		defer timeout.Stop()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return portalChatReply{}, errors.New("could not create Portal Chat request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Language", locale)
	res, err := client.Do(req)
	if err != nil {
		return portalChatReply{}, errors.New("Portal Chat connection failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return portalChatReply{}, fmt.Errorf("unexpected Portal Chat response (HTTP %d)", res.StatusCode)
	}
	if timeout != nil && res.Header.Get("X-Portal-PyBot-Only") == "true" {
		timeout.Stop()
	}
	return portalAnswer(res.Body, onEscalation, portalProgress{emit: progress, locale: locale})
}

// Keep room for the current question and obey Portal Chat's 20-message window.
func budgetPortalHistory(history []portalTurn, question string) []portalTurn {
	remaining := 3000 - portalTokenEstimate(question)
	first := len(history)
	for first > 0 && len(history)-first < 9 {
		turn := history[first-1]
		remaining -= portalTokenEstimate(turn.Speaker) + portalTokenEstimate(turn.Question) + portalTokenEstimate(turn.Answer) + 12
		if remaining < 0 {
			break
		}
		first--
	}
	return history[first:]
}

func portalTokenEstimate(text string) int {
	var ascii, nonASCII int
	for _, r := range text {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			nonASCII++
		}
	}
	return (ascii+2)/3 + nonASCII*2
}

type portalChatReply struct {
	text              string
	debug             string
	experiment        *portalExperiment
	process           *portalExperiment
	showRoundsInGroup bool
}

type portalProgress struct {
	emit   func(string) error
	locale string
}

func portalAnswer(body io.Reader, onEscalation func(string) error, progress ...portalProgress) (portalChatReply, error) {
	reply, err := portalStreamText(body, 16<<10, onEscalation, progress...)
	if err != nil {
		return portalChatReply{}, err
	}
	if reply.experiment != nil {
		return reply, nil
	}
	reply.text = bridge.PlainText(limitPortalReply(cleanPortalReply(reply.text)))
	if reply.text == "" {
		return portalChatReply{}, errors.New("empty Portal Chat answer")
	}
	reply.debug = bridge.PlainText(cleanPortalReply(reply.debug))
	if utf8.RuneCountInString(reply.debug) > 250 {
		reply.debug = ""
	}
	return reply, nil
}

func cleanPortalReply(text string) string {
	return strings.Map(func(r rune) rune {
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
	}, strings.TrimSpace(text))
}

func limitPortalReply(text string) string {
	if runes := []rune(text); len(runes) > 500 {
		return string(runes[:499]) + "…"
	}
	return text
}

func portalReplyText(answer, debug string) string {
	if debug == "" {
		return answer
	}
	return limitPortalReply(debug + "\n\n" + answer)
}

func portalStreamText(body io.Reader, maxBytes int, onEscalation func(string) error, progress ...portalProgress) (portalChatReply, error) {
	var delivery portalProgress
	if len(progress) > 0 {
		delivery = progress[0]
	}
	scanner := bufio.NewScanner(body)
	var answer strings.Builder
	var scanned int
	var experiment *portalExperiment
	partial := func(code string) (portalChatReply, error) {
		if experiment == nil {
			return portalChatReply{}, errors.New("incomplete Portal Chat stream")
		}
		experiment.Status = append(experiment.Status, `{"code":"`+code+`"}`)
		return portalChatReply{text: answer.String(), experiment: experiment}, nil
	}
	var debug, legacyPrefix string
	var process *portalExperiment
	showRoundsInGroup := false
	finished := false
	for scanner.Scan() {
		scanned += len(scanner.Bytes()) + 1
		if experiment == nil && scanned > 1<<20 {
			return portalChatReply{}, errors.New("Portal Chat response is too large")
		}
		line, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			if finished && experiment != nil {
				return portalChatReply{text: answer.String(), experiment: experiment}, nil
			}
			if finished && answer.Len() > 0 {
				text := answer.String()
				if remainder, ok := strings.CutPrefix(text, legacyPrefix); ok && legacyPrefix != "" {
					text = remainder
					if debug == "" {
						debug = legacyPrefix
					}
				}
				return portalChatReply{text: text, debug: debug, process: process, showRoundsInGroup: showRoundsInGroup}, nil
			}
			break
		}
		var chunk struct {
			Type             string          `json:"type"`
			Data             json.RawMessage `json:"data"`
			Delta            string          `json:"delta"`
			FinishReason     string          `json:"finishReason"`
			ProviderMetadata struct {
				Portal struct {
					RouteDebug             string `json:"routeDebug"`
					RouteDebugPrefix       string `json:"routeDebugPrefix"`
					ShowPyBotRoundsInGroup bool   `json:"showPyBotRoundsInGroup"`
				} `json:"portal"`
			} `json:"providerMetadata"`
		}
		if err := json.Unmarshal([]byte(line), &chunk); err != nil || finished {
			break
		}
		switch chunk.Type {
		case "data-pybot-experiment":
			if experiment == nil {
				experiment = &portalExperiment{}
			}
		case "data-pybot-faq", "data-pybot-round", "data-pybot-debug", "data-pybot-status":
			if experiment != nil {
				if err := experiment.append(chunk.Type, chunk.Data, delivery.emit, delivery.locale); err != nil {
					return partial("invalid-event")
				}
				continue
			}
			// Hybrid rounds stay buffered until the answer is known to stand.
			if process == nil {
				process = &portalExperiment{}
			}
			if err := process.append(chunk.Type, chunk.Data, nil, delivery.locale); err != nil {
				return portalChatReply{}, errors.New("invalid Portal Chat process event")
			}
		case "data-pybot-escalation":
			if experiment != nil {
				continue
			}
			if onEscalation != nil {
				var reasoning string
				if err := json.Unmarshal(chunk.Data, &reasoning); err != nil {
					return portalChatReply{}, err
				}
				if err := onEscalation(reasoning); err != nil {
					return portalChatReply{}, err
				}
				onEscalation = nil
			}
		case "text-start":
			metadata := chunk.ProviderMetadata.Portal
			if metadata.RouteDebug != "" || metadata.RouteDebugPrefix != "" {
				debug, legacyPrefix = metadata.RouteDebug, metadata.RouteDebugPrefix
			}
			showRoundsInGroup = metadata.ShowPyBotRoundsInGroup
		case "text-delta":
			if experiment == nil && answer.Len()+len(chunk.Delta) > maxBytes {
				return portalChatReply{}, errors.New("Portal Chat response is too large")
			}
			answer.WriteString(chunk.Delta)
		case "error", "abort":
			if experiment != nil {
				return partial(chunk.Type)
			}
			return portalChatReply{}, errors.New("Portal Chat reported an error")
		case "finish":
			if experiment == nil && chunk.FinishReason != "stop" {
				return portalChatReply{}, errors.New("Portal Chat did not complete the answer")
			}
			finished = true
		}
	}
	return partial("incomplete")
}
