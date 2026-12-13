package bot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

type portalTestFeature struct{ bridge.Feature }

func (portalTestFeature) Close() {}

type portalTestAdapter struct {
	bridge.Adapter
	replies chan bridge.Event
}

func (portalTestAdapter) Instance() string { return "test-bot" }

func (a portalTestAdapter) Send(_ context.Context, group, text, replyID string) bridge.Delivery {
	a.replies <- bridge.Event{Group: group, Content: text, ID: replyID}
	return bridge.Delivery{Status: "delivered"}
}

func (a portalTestAdapter) SendReferencedReply(ctx context.Context, event bridge.Event, text string) (bridge.Delivery, string) {
	return a.Send(ctx, event.Group, text, event.ID), "ref-" + event.ID
}

func waitForPortalIdle(t *testing.T, portal *portalChat) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		var count int
		if err := portal.db.QueryRow("SELECT count(*) FROM portal_queue WHERE finished IS NULL").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("Portal Chat queue did not drain")
}

func TestPortalSendsEscalationBeforeAnswer(t *testing.T) {
	for _, reasoning := range []string{"", "FAQ 查无结果"} {
		t.Run("reasoning="+reasoning, func(t *testing.T) {
			releaseAnswer := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					StreamPyBotEscalation bool `json:"streamPyBotEscalation"`
				}
				if err := bridgeapi.Decode(r.Body, 8192, &request); err != nil || !request.StreamPyBotEscalation {
					t.Errorf("escalation events not requested: %+v, %v", request, err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"data-pybot-escalation\",\"data\":%q}\n\n", reasoning)
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-releaseAnswer:
				}
				// A repeated event must never produce a second notice.
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"data-pybot-escalation\",\"data\":%q}\n\n", reasoning)
				_, _ = fmt.Fprint(w, "data: {\"type\":\"text-delta\",\"delta\":\"LLM 正文\"}\n\n"+
					"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			db, closeDB, err := bridgeapi.OpenSQLite(":memory:", "")
			if err != nil {
				t.Fatal(err)
			}
			defer closeDB()
			adapter := portalTestAdapter{replies: make(chan bridge.Event, 8)}
			feature, err := withPortalChat(func(bridge.Dependencies) (bridge.Feature, error) {
				return portalTestFeature{}, nil
			}, map[string]string{"community": server.URL}, portalSettings{})(bridge.Dependencies{DB: db, Adapter: adapter})
			if err != nil {
				t.Fatal(err)
			}
			defer feature.Close()
			portal := feature.(*portalChat)
			event := bridge.Event{Group: "test-group", ID: "message"}
			portal.AdmitMention(event, "community", "服务器在哪里？")
			requireReply := func(want string) {
				t.Helper()
				select {
				case got := <-adapter.replies:
					if got.ID != event.ID || got.Group != event.Group || got.Content != want {
						t.Fatalf("reply = %+v, want %q", got, want)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("missing reply %q", want)
				}
			}
			if reasoning != "" {
				requireReply(reasoning)
			}
			requireReply("escalate_model called")
			close(releaseAnswer)
			requireReply("LLM 正文")
			waitForPortalIdle(t, portal)
			topics, err := portal.topics.load(context.Background(), event.Group, time.Now())
			if turns := topics[portalMainTopic].Turns; err != nil || len(turns) != 1 || turns[0].Answer != "LLM 正文" || len(adapter.replies) != 0 {
				t.Fatalf("conversation = %+v, extra replies = %d, error = %v", turns, len(adapter.replies), err)
			}
		})
	}
}

func TestPortalMentionSubmitsOnceAndRepliesToSource(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var payload struct {
			Messages []struct {
				ID, Role string
				Parts    []struct{ Type, Text string }
			}
		}
		if err := bridgeapi.Decode(r.Body, 8192, &payload); err != nil {
			t.Error(err)
		} else if len(payload.Messages) != 1 || len(payload.Messages[0].ID) != 64 ||
			payload.Messages[0].Role != "user" || len(payload.Messages[0].Parts) != 1 ||
			payload.Messages[0].Parts[0].Type != "text" || payload.Messages[0].Parts[0].Text != "你好" {
			t.Errorf("unexpected Portal Chat request: %+v", payload)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/chat" || r.Header.Get("Accept-Language") != "zh-CN" {
			t.Errorf("unexpected request metadata: %s %s %s", r.Method, r.URL.Path, r.Header.Get("Accept-Language"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"reasoning-delta\",\"delta\":\"hidden\"}\n\n" +
			"data: {\"type\":\"text-start\",\"providerMetadata\":{\"portal\":{\"routeDebug\":\"当前消息已分流到 pybot。\\n\\n\"}}}\n\n" +
			"data: {\"type\":\"text-delta\",\"delta\":\"你好\"}\n\n" +
			"data: {\"type\":\"text-delta\",\"delta\":\"！\"}\n\n" +
			"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n" +
			"data: [DONE]\n\n"))
	}))
	defer server.Close()
	db, closeDB, err := bridgeapi.OpenSQLite(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	adapter := portalTestAdapter{replies: make(chan bridge.Event, 2)}
	register := withPortalChat(func(bridge.Dependencies) (bridge.Feature, error) {
		return portalTestFeature{}, nil
	}, map[string]string{"community": server.URL + "/api/chat"}, portalSettings{})
	feature, err := register(bridge.Dependencies{
		DB: db, Adapter: adapter, Groups: map[string]bridge.Group{"community": {Locale: "zh-CN"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer feature.Close()
	portal := feature.(*portalChat)
	event := bridge.Event{Group: "qq-group", ID: "message"}
	portal.AdmitMention(event, "other", "你好")
	portal.AdmitMention(event, "community", " 你好 ")
	portal.AdmitMention(event, "community", "你好")
	waitForPortalIdle(t, portal)
	if requests.Load() != 1 || len(adapter.replies) != 1 {
		t.Fatalf("expected one request and reply, got %d requests and %d replies", requests.Load(), len(adapter.replies))
	}
	if reply := <-adapter.replies; reply.Group != event.Group || reply.ID != event.ID || reply.Content != "当前消息已分流到 pybot。\n\n你好！" {
		t.Fatalf("unexpected QQ reply: %+v", reply)
	}
	topics, err := portal.topics.load(context.Background(), event.Group, time.Now())
	if turns := topics[portalMainTopic].Turns; err != nil || len(turns) != 1 || turns[0].Answer != "你好！" {
		t.Fatalf("unexpected saved conversation %+v, error = %v", turns, err)
	}
}

func TestPortalAnswerRejectsIncompleteStreams(t *testing.T) {
	for _, stream := range []string{
		"data: {\"type\":\"text-delta\",\"delta\":\"partial\"}\n",
		"data: {\"type\":\"text-delta\",\"delta\":\"partial\"}\ndata: {\"type\":\"error\"}\ndata: [DONE]\n",
		"data: [DONE]\n",
	} {
		if reply, err := portalAnswer(strings.NewReader(stream), nil); err == nil || reply != (portalChatReply{}) {
			t.Fatalf("unexpected Portal Chat answer %+v, %v", reply, err)
		}
	}
}

func TestPortalAnswerReadsLegacyRouteDebugOnce(t *testing.T) {
	stream := "data: {\"type\":\"text-start\",\"providerMetadata\":{\"portal\":{\"routeDebugPrefix\":\"Routed to pybot.\\n\\n\"}}}\n\n" +
		"data: {\"type\":\"text-delta\",\"delta\":\"Routed to pybot.\\n\\nAnswer\"}\n\n" +
		"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\ndata: [DONE]\n\n"
	reply, err := portalAnswer(strings.NewReader(stream), nil)
	if err != nil || reply.text != "Answer" || reply.debug != "Routed to pybot." {
		t.Fatalf("unexpected Portal Chat answer %+v, %v", reply, err)
	}
}

func TestTemporaryQuoteMatchesOnlyOneReplyFromTheSameSender(t *testing.T) {
	visible := "当前消息已分流到 pybot。\n\nNice to meet you, Samuel."
	first := portalTurn{ID: "intro", Reference: "REFIDX_intro", QuoteHash: bridgeapi.Fingerprint(visible), Sender: "samuel"}
	topics := map[string]portalTopic{
		"main": {ID: "main", Epoch: "epoch", Turns: []portalTurn{first, {ID: "later"}}},
	}
	event := bridge.Event{Quoted: true, Reference: "TMP_quote", QuotedText: visible}
	if route := selectPortalRoute(topics, event, "followup", "samuel", "", ordinaryQuestion); route.ForkAt != first.ID {
		t.Fatalf("temporary quote did not resolve to the introduction: %+v", route)
	}
	if route := selectPortalRoute(topics, event, "followup", "other", "", ordinaryQuestion); route.Hint != "missing-context" {
		t.Fatalf("different sender matched the quoted text: %+v", route)
	}
	topics["copy"] = portalTopic{ID: "copy", Turns: []portalTurn{first}}
	if route := selectPortalRoute(topics, event, "followup", "samuel", "", ordinaryQuestion); route.Hint != "ambiguous" {
		t.Fatalf("duplicate quoted text selected a turn: %+v", route)
	}
}

func TestPortalUsesOnlyTheSelectedConversation(t *testing.T) {
	type portalRequest struct {
		messages []string
		effort   string
	}
	requests := make(chan portalRequest, 12)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ReasoningEffort string
			Messages        []struct {
				Role  string
				Parts []struct{ Text string }
			}
		}
		if err := bridgeapi.Decode(r.Body, 32768, &payload); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		var messages []string
		for _, message := range payload.Messages {
			messages = append(messages, message.Role+":"+message.Parts[0].Text)
		}
		requests <- portalRequest{messages, payload.ReasoningEffort}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"text-delta\",\"delta\":\"回答\"}\n\ndata: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	db, closeDB, err := bridgeapi.OpenSQLite(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	adapter := portalTestAdapter{replies: make(chan bridge.Event, 1)}
	feature, err := withPortalChat(func(bridge.Dependencies) (bridge.Feature, error) {
		return portalTestFeature{}, nil
	}, map[string]string{"community": server.URL, "other": server.URL}, portalSettings{})(bridge.Dependencies{
		DB: db, Adapter: adapter,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer feature.Close()
	portal := feature.(*portalChat)
	mention := func(group, sender, id, ref, question, wantReply string, wantHistory, absent []string) {
		t.Helper()
		event := bridge.Event{
			Group: group, Sender: sender, ID: id, Reference: ref, Quoted: ref != "", Mentioned: true,
		}
		if ref == "TMP_name-recall" {
			event.QuotedText = "回答"
		}
		portal.AdmitMention(event, group, question)
		waitForPortalIdle(t, portal)
		// Exercise conversation selection independently of the rate window.
		if _, err := db.Exec("UPDATE portal_queue SET started=? WHERE finished IS NOT NULL", time.Now().Add(-time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if len(requests) != 0 {
			got := <-requests
			if wantHistory == nil {
				t.Fatalf("%s reached Portal Chat without a valid route: %+v", id, got)
			}
			for _, text := range wantHistory {
				if !strings.Contains(strings.Join(got.messages, "\n"), text) {
					t.Errorf("%s missing %q in %v", id, text, got.messages)
				}
			}
			for _, text := range absent {
				if strings.Contains(strings.Join(got.messages, "\n"), text) {
					t.Errorf("%s unexpectedly included %q in %v", id, text, got.messages)
				}
			}
			wantEffort := "low"
			if strings.Contains(question, "深度思考") {
				wantEffort = "high"
			}
			if got.effort != wantEffort {
				t.Errorf("%s effort = %s, want %s", id, got.effort, wantEffort)
			}
		} else if wantHistory != nil {
			t.Errorf("%s did not reach Portal Chat", id)
		}
		if len(adapter.replies) == 0 {
			if wantReply != "" {
				t.Errorf("%s received no reply", id)
			}
		} else if got := <-adapter.replies; got.Content != wantReply || got.Group != group || got.ID != id {
			t.Errorf("%s reply = %+v, want %q", id, got, wantReply)
		}
	}
	mention("community", "A", "1", "", "first question", "回答", []string{"user:first question"}, nil)
	mention("community", "B", "2", "", "second question", "回答", []string{"first question", "user:second question"}, nil)
	mention("other", "A", "3", "ref-1", "foreign quote", portalMissingContext.zh, nil, nil)
	mention("community", "A", "4", "ref-1", "绑定", "", nil, nil)
	mention("community", "C", "5", "ref-2", "third question", "回答", []string{"first question", "second question", "user:third question"}, nil)
	mention("community", "A", "6", "ref-1", "earlier branch", "回答", []string{"first question", "user:earlier branch"}, []string{"second question", "third question"})
	mention("community", "A", "7", "", "继续问：ambiguous", portalAmbiguousContext.zh, nil, nil)
	mention("community", "A", "8", "", "请深度思考：main fourth", "回答", []string{"third question", "user:请深度思考：main fourth"}, []string{"earlier branch"})
	mention("community", "B", "9", "", "新话题 separate branch", "回答", []string{"user:separate branch"}, []string{"main fourth", "earlier branch"})
	mention("community", "B", "10", "ref-9", "继续问：explicit quote", "回答", []string{"separate branch", "user:explicit quote"}, []string{"main fourth"})
	mention("community", "B", "11", "ref-9", "新话题 conflict", portalConflictingContext.zh, nil, nil)
	mention("community", "A", "12", "", "称呼 Alice", portalNameSet.zh, nil, nil)
	mention("community", "A", "13", "", "preferred name request", "回答", []string{"Current speaker label: \"Alice (", "user:preferred name request"}, nil)
	mention("community", "A", "14", "", "清除称呼", portalNameCleared.zh, nil, nil)
	mention("community", "A", "15", "", "anonymous request", "回答", []string{"Current speaker label: \"Member ", "user:anonymous request"}, nil)
	mention("other", "A", "16", "", "I am Samuel Cheston.", "回答", []string{"user:I am Samuel Cheston."}, nil)
	mention("other", "A", "17", "TMP_name-recall", "what’s my name", "回答", []string{"user:I am Samuel Cheston.\nassistant:回答\nuser:what’s my name"}, nil)
}

func TestPortalReasoningEffort(t *testing.T) {
	for question, want := range map[string]string{
		"请深入分析这个问题":                       "high",
		"Please THINK   DEEPLY about it.": "high",
		"不用深度思考，直接给我结论":                   "low",
		"Don't think deeply about it.":    "low",
		"What is the server address?":     "low",
	} {
		if got := portalReasoningEffort(question); got != want {
			t.Errorf("portalReasoningEffort(%q) = %q, want %q", question, got, want)
		}
	}
}

func TestPortalTopicExpiresAfterLastDeliveredReply(t *testing.T) {
	var topics portalTopics
	ctx := context.Background()
	now := time.Now()
	topic := portalTopic{ID: portalMainTopic}
	topic.add(portalTurn{ID: "turn", Question: "question", Answer: "answer", Reference: "ref"}, "A", now)
	if err := topics.save(ctx, "community", topic); err != nil {
		t.Fatal(err)
	}
	event := bridge.Event{Group: "community", Sender: "B", Quoted: true, Reference: "ref"}
	active, err := topics.load(ctx, event.Group, now.Add(portalTopicLifetime-time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if route := selectPortalRoute(active, event, "id", "B", "", ordinaryQuestion); route.Topic != topic.ID || !route.HeadAtAdmission {
		t.Fatalf("unexpired cross-sender quote failed: %+v", route)
	}
	expired, err := topics.load(ctx, event.Group, now.Add(portalTopicLifetime))
	if err != nil {
		t.Fatal(err)
	}
	if route := selectPortalRoute(expired, event, "id", "B", "", ordinaryQuestion); route.Hint != "missing-context" {
		t.Fatalf("expired quote resolved: %+v", route)
	}
}

func TestPyBotExperimentRepliesPreserveUnicodeAndProgress(t *testing.T) {
	long := strings.Repeat("中文🙂\n", 120_000) + "末"
	var stream strings.Builder
	frame := func(data string) { fmt.Fprintf(&stream, "data: %s\n\n", data) }
	frame(`{"type":"data-pybot-experiment","data":{"enabled":true}}`)
	frame(`{"type":"data-pybot-faq","data":{"fragment":0,"text":"FAQ answer"}}`)
	frame(`{"type":"data-pybot-faq","data":{"complete":true}}`)
	frame(`{"type":"data-pybot-round","data":{"round":1,"area":"meta","selected":0}}`)
	for i, runes := 0, []rune(long); len(runes) > 0; i++ {
		n := min(len(runes), 2048)
		part := string(runes[:n])
		frame(fmt.Sprintf(`{"type":"data-pybot-round","data":{"round":1,"area":"candidate","candidate":0,"fragment":%d,"text":%q}}`, i, part))
		frame(fmt.Sprintf(`{"type":"data-pybot-round","data":{"round":1,"area":"reply","fragment":%d,"text":%q}}`, i, part))
		runes = runes[n:]
	}
	frame(`{"type":"data-pybot-round","data":{"round":1,"area":"end"}}`)
	for _, part := range portalReplySegments(long) {
		frame(fmt.Sprintf(`{"type":"text-delta","delta":%q}`, part))
	}
	frame(`{"type":"finish","finishReason":"stop"}`)
	frame("[DONE]")
	var progressive []string
	answer, err := portalAnswer(strings.NewReader(stream.String()), nil, portalProgress{locale: "en", emit: func(text string) error {
		progressive = append(progressive, strings.Join(portalReplySegments(text), ""))
		return nil
	}})
	if err != nil || answer.experiment == nil || answer.text != long {
		t.Fatalf("long response: %d bytes, experiment %t, %v", len(answer.text), answer.experiment != nil, err)
	}
	if len(progressive) != 2 || progressive[0] != "FAQ\nFAQ answer" ||
		progressive[1] != "PyBot · Thinking process · 1\n1 ✓\n"+long {
		t.Fatalf("progress: received %d sections", len(progressive))
	}
	sections := answer.experiment.sections(answer.text, "en")
	if len(sections) != 1 || strings.Join(portalReplySegments(sections[0]), "") != "PyBot · Answer\n"+long {
		t.Fatalf("final: received %d sections", len(sections))
	}
}
