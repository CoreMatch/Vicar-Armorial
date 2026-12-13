package bot

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
	"github.com/redis/go-redis/v9"
)

const portalTopicLifetime = 24 * time.Hour
const portalHistoryTurns = 64
const portalMainTopic = "main"

type portalTurn struct {
	ID        string    `json:"id"`
	Speaker   string    `json:"speaker"`
	Question  string    `json:"question"`
	Answer    string    `json:"answer"`
	Reference string    `json:"reference,omitempty"`
	QuoteHash string    `json:"quoteHash,omitempty"`
	Sender    string    `json:"sender,omitempty"`
	Delivered time.Time `json:"delivered"`
}

type portalTopic struct {
	ID               string          `json:"id"`
	Epoch            string          `json:"epoch"`
	Turns            []portalTurn    `json:"turns"`
	Participants     map[string]bool `json:"participants"`
	LastReply        time.Time       `json:"lastReply"`
	HasGap           bool            `json:"hasGap,omitempty"`
	CompactedThrough time.Time       `json:"compactedThrough,omitempty"`
}

type portalRoute struct {
	Topic           string            `json:"topic,omitempty"`
	TopicEpoch      string            `json:"topicEpoch,omitempty"`
	ForkTopic       string            `json:"forkTopic,omitempty"`
	ForkEpoch       string            `json:"forkEpoch,omitempty"`
	ForkAt          string            `json:"forkAt,omitempty"`
	HeadAtAdmission bool              `json:"headAtAdmission,omitempty"`
	Hint            string            `json:"hint,omitempty"`
	Speaker         string            `json:"speaker,omitempty"`
	AccountLookup   string            `json:"accountLookup,omitempty"`
	ChangeName      bool              `json:"changeName,omitempty"`
	RouteDebug      string            `json:"routeDebug,omitempty"`
	Experiment      *portalExperiment `json:"experiment,omitempty"`
	Process         *portalExperiment `json:"process,omitempty"`
	ShowRounds      bool              `json:"showRoundsInGroup,omitempty"`
}

type portalTopics struct {
	mu        sync.Mutex
	groups    map[string]map[string]portalTopic
	summaries map[string]portalSummary
	redis     *redis.Client
	key       string
}

type portalHint struct{ zh, en string }

var portalMissingContext = portalHint{
	zh: "找不到这段对话的上下文。请补充背景后重新 @Vicar。",
	en: "I couldn't find that conversation. Add some context and mention Vicar again.",
}
var portalAmbiguousContext = portalHint{
	zh: "当前有多个话题。请引用你想继续的那条 Vicar 回复，再 @Vicar 提问。",
	en: "You have several active topics. Quote the Vicar reply you want to follow up on.",
}
var portalConflictingContext = portalHint{
	zh: "引用回复和「新话题」冲突。请去掉引用以新开话题，或去掉「新话题」以继续引用的对话。",
	en: "Drop the quote to start a new topic, or drop the new-topic instruction to continue the quoted conversation.",
}
var portalMissingQuestion = portalHint{zh: "请补充要追问的问题。", en: "Please include your follow-up question."}

var portalRouteHints = map[string]portalHint{
	"missing-context": portalMissingContext, "ambiguous": portalAmbiguousContext,
	"conflict": portalConflictingContext, "missing-question": portalMissingQuestion, "invalid-name": portalInvalidName,
}

type portalQuestionMode int

const (
	ordinaryQuestion portalQuestionMode = iota
	followupQuestion
	newTopicQuestion
)

func portalQuestion(text string) (string, portalQuestionMode) {
	separator := func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("：:，,、", r)
	}
	for _, prefix := range []string{"接着问", "继续问", "新话题"} {
		if rest, found := strings.CutPrefix(text, prefix); found {
			first, _ := utf8.DecodeRuneInString(rest)
			if rest == "" || separator(first) {
				mode := followupQuestion
				if prefix == "新话题" {
					mode = newTopicQuestion
				}
				return strings.TrimLeftFunc(rest, separator), mode
			}
		}
	}
	if strings.HasPrefix(strings.ToLower(text), "follow-up:") {
		return strings.TrimSpace(text[len("follow-up:"):]), followupQuestion
	}
	return text, ordinaryQuestion
}

func selectPortalRoute(topics map[string]portalTopic, event bridge.Event, id, sender, speaker string, mode portalQuestionMode) portalRoute {
	if event.Quoted {
		if mode == newTopicQuestion {
			return portalRoute{Hint: "conflict"}
		}
		for _, topic := range topics {
			for i, turn := range topic.Turns {
				if event.Reference == "" || event.Reference != turn.Reference {
					continue
				}
				return routeFromQuote(topic, i, id, speaker)
			}
		}
		if sender != "" && event.QuotedText != "" {
			hash := bridgeapi.Fingerprint(event.QuotedText)
			var matched portalRoute
			for _, topic := range topics {
				for i, turn := range topic.Turns {
					if turn.Sender != sender || turn.QuoteHash != hash {
						continue
					}
					if matched.Topic != "" {
						return portalRoute{Hint: "ambiguous"}
					}
					matched = routeFromQuote(topic, i, id, speaker)
				}
			}
			if matched.Topic != "" {
				return matched
			}
		}
		return portalRoute{Hint: "missing-context"}
	}
	if mode == newTopicQuestion {
		return portalRoute{Topic: id, Speaker: speaker}
	}
	if mode == followupQuestion {
		var selected string
		for _, topic := range topics {
			if !topic.Participants[sender] {
				continue
			}
			if selected != "" {
				return portalRoute{Hint: "ambiguous"}
			}
			selected = topic.ID
		}
		if selected == "" {
			return portalRoute{Hint: "missing-context"}
		}
		return portalRoute{Topic: selected, TopicEpoch: topics[selected].Epoch, Speaker: speaker}
	}
	return portalRoute{Topic: portalMainTopic, Speaker: speaker}
}

func routeFromQuote(topic portalTopic, turn int, id, speaker string) portalRoute {
	if turn == len(topic.Turns)-1 {
		return portalRoute{Topic: topic.ID, TopicEpoch: topic.Epoch, HeadAtAdmission: true, Speaker: speaker}
	}
	return portalRoute{Topic: id, ForkTopic: topic.ID, ForkEpoch: topic.Epoch, ForkAt: topic.Turns[turn].ID, Speaker: speaker}
}

func portalContext(topics map[string]portalTopic, route portalRoute) (portalTopic, bool) {
	if topic, ok := topics[route.Topic]; ok {
		return topic, route.TopicEpoch == "" || topic.Epoch == route.TopicEpoch
	}
	topic := portalTopic{ID: route.Topic}
	if route.ForkTopic == "" {
		return topic, route.TopicEpoch == "" && !route.HeadAtAdmission
	}
	parent, found := topics[route.ForkTopic]
	if found && parent.Epoch == route.ForkEpoch {
		for i, turn := range parent.Turns {
			if turn.ID == route.ForkAt {
				topic.Turns = slices.Clone(parent.Turns[:i+1])
				topic.HasGap, topic.CompactedThrough = parent.HasGap, parent.CompactedThrough
				for j := range topic.Turns {
					// Provider reply references continue to identify the original topic.
					topic.Turns[j].Reference = ""
					topic.Turns[j].QuoteHash = ""
				}
				return topic, true
			}
		}
	}
	return portalTopic{}, false
}

func (topic *portalTopic) add(turn portalTurn, sender string, delivered time.Time) bool {
	for _, prior := range topic.Turns {
		if prior.ID == turn.ID {
			return false
		}
	}
	if topic.Participants == nil {
		topic.Participants = make(map[string]bool)
	}
	if topic.Epoch == "" {
		topic.Epoch = turn.ID
	}
	if sender != "" {
		topic.Participants[sender] = true
	}
	turn.Delivered = delivered
	topic.Turns = append(topic.Turns, turn)
	if excess := len(topic.Turns) - portalHistoryTurns; excess > 0 {
		topic.CompactedThrough = topic.Turns[excess-1].Delivered
		topic.Turns = slices.Delete(topic.Turns, 0, excess)
		topic.HasGap = true
	}
	topic.LastReply = delivered
	return true
}

func (s *portalTopics) groupKey(group string) string {
	return s.key + ":group:" + bridgeapi.Fingerprint(group)
}

func (s *portalTopics) load(ctx context.Context, group string, now time.Time) (map[string]portalTopic, error) {
	result := make(map[string]portalTopic)
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for id, topic := range s.groups[group] {
			if topic.LastReply.Add(portalTopicLifetime).After(now) {
				topic.Turns = slices.Clone(topic.Turns)
				participants := make(map[string]bool, len(topic.Participants))
				for user := range topic.Participants {
					participants[user] = true
				}
				topic.Participants = participants
				result[id] = topic
			} else {
				delete(s.groups[group], id)
			}
		}
		return result, nil
	}
	key := s.groupKey(group)
	ids, err := s.redis.ZRangeByScore(ctx, key+":topics", &redis.ZRangeBy{
		Min: "(" + strconv.FormatInt(now.UnixMilli(), 10), Max: "+inf",
	}).Result()
	if err != nil || len(ids) == 0 {
		return result, err
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = key + ":topic:" + id
	}
	values, err := s.redis.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for i, value := range values {
		if value == nil {
			continue
		}
		raw, ok := value.(string)
		var topic portalTopic
		if !ok || json.Unmarshal([]byte(raw), &topic) != nil || topic.ID != ids[i] {
			return nil, errors.New("invalid Portal Chat topic state")
		}
		if topic.LastReply.Add(portalTopicLifetime).After(now) {
			result[topic.ID] = topic
		}
	}
	return result, nil
}

func (s *portalTopics) save(ctx context.Context, group string, topic portalTopic) error {
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.groups == nil {
			s.groups = make(map[string]map[string]portalTopic)
		}
		if s.groups[group] == nil {
			s.groups[group] = make(map[string]portalTopic)
		}
		s.groups[group][topic.ID] = topic
		return nil
	}
	key := s.groupKey(group)
	data, err := json.Marshal(topic)
	if err != nil {
		return err
	}
	expiry := topic.LastReply.Add(portalTopicLifetime)
	ttl := time.Until(expiry)
	if ttl <= 0 {
		return nil
	}
	_, err = s.redis.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.Set(ctx, key+":topic:"+topic.ID, data, ttl)
		pipe.ZRemRangeByScore(ctx, key+":topics", "-inf", strconv.FormatInt(time.Now().UnixMilli(), 10))
		pipe.ZAdd(ctx, key+":topics", redis.Z{Member: topic.ID, Score: float64(expiry.UnixMilli())})
		pipe.Expire(ctx, key+":topics", portalTopicLifetime)
		return nil
	})
	return err
}

func (s *portalTopics) prune(now time.Time) {
	if s.redis != nil {
		return // Redis expires raw topic keys independently of other groups and topics.
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for group, topics := range s.groups {
		for id, topic := range topics {
			if !topic.LastReply.Add(portalTopicLifetime).After(now) {
				delete(topics, id)
			}
		}
		if len(topics) == 0 {
			delete(s.groups, group)
		}
	}
}
