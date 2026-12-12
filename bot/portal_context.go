package bot

import (
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/CoreMatch/Vicar/bridge"
)

const portalTopicLifetime = 10 * time.Minute
const portalHistoryTurns = 3
const portalTopicLimit = 256

type portalTurn struct {
	id, question, answer, reference string
}

type portalTopic struct {
	group, sender string
	turns         []portalTurn
	lastReply     time.Time
	busy          bool
}

type portalTopics struct {
	mu     sync.Mutex
	topics map[string]*portalTopic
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
var portalBusy = portalHint{
	zh: "这个话题正在处理，或聊天请求过多。请稍后再试。",
	en: "This topic is still processing or chat is at capacity. Please try again shortly.",
}
var portalMissingQuestion = portalHint{zh: "请补充要追问的问题。", en: "Please include your follow-up question."}

func portalQuestion(text string) (string, bool) {
	separator := func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("：:，,、", r)
	}
	for _, prefix := range []string{"接着问", "继续问"} {
		if rest, found := strings.CutPrefix(text, prefix); found {
			first, _ := utf8.DecodeRuneInString(rest)
			if rest == "" || separator(first) {
				return strings.TrimLeftFunc(rest, separator), true
			}
		}
	}
	if strings.HasPrefix(strings.ToLower(text), "follow-up:") {
		return strings.TrimSpace(text[len("follow-up:"):]), true
	}
	return text, false
}

func (s *portalTopics) begin(event bridge.Event, id string, followup bool, now time.Time) (*portalTopic, *portalHint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(now)
	if event.Sender == "" {
		if event.Quoted || followup {
			return nil, &portalMissingContext
		}
		return nil, nil
	}
	var history []portalTurn
	if event.Quoted || followup {
		topic, turn, hint := s.resolve(event)
		if hint != nil {
			return nil, hint
		}
		if turn == len(topic.turns)-1 {
			if topic.busy {
				return nil, &portalBusy
			}
			topic.busy = true
			return topic, nil
		}
		history = slices.Clone(topic.turns[:turn+1])
		for i := range history {
			// A reply index belongs to the topic that originally published it.
			history[i].reference = ""
		}
	}
	if len(s.topics) >= portalTopicLimit {
		var oldestID string
		var oldest *portalTopic
		for id, topic := range s.topics {
			if !topic.busy && (oldest == nil || topic.lastReply.Before(oldest.lastReply)) {
				oldestID, oldest = id, topic
			}
		}
		if oldest != nil {
			delete(s.topics, oldestID)
		}
	}
	topic := &portalTopic{group: event.Group, sender: event.Sender, turns: history, busy: true}
	if s.topics == nil {
		s.topics = make(map[string]*portalTopic)
	}
	s.topics[id] = topic
	return topic, nil
}

func (s *portalTopics) resolve(event bridge.Event) (*portalTopic, int, *portalHint) {
	var latest *portalTopic
	for _, topic := range s.topics {
		if topic.group != event.Group || topic.sender != event.Sender {
			continue
		}
		if event.Quoted {
			for i, turn := range topic.turns {
				if event.Reference != "" && turn.reference == event.Reference {
					return topic, i, nil
				}
			}
			continue
		}
		if latest != nil {
			return nil, 0, &portalAmbiguousContext
		}
		latest = topic
	}
	if latest == nil {
		return nil, 0, &portalMissingContext
	}
	return latest, len(latest.turns) - 1, nil
}

func (s *portalTopics) finish(topic *portalTopic, id string, turn portalTurn, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	topic.busy = false
	if turn.answer == "" {
		if s.topics[id] == topic {
			delete(s.topics, id)
		}
		return
	}
	if len(topic.turns) == portalHistoryTurns {
		topic.turns = slices.Delete(topic.turns, 0, 1)
	}
	topic.turns = append(topic.turns, turn)
	topic.lastReply = now
}

// prune requires the caller to hold mu.
func (s *portalTopics) prune(now time.Time) {
	for id, topic := range s.topics {
		if !topic.busy && !now.Before(topic.lastReply.Add(portalTopicLifetime)) {
			delete(s.topics, id)
		}
	}
}
