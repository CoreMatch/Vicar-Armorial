package bot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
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
	}, map[string]string{"community": server.URL + "/api/chat"})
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
	if reply := <-adapter.replies; reply.Group != event.Group || reply.ID != event.ID || reply.Content != "你好！" {
		t.Fatalf("unexpected QQ reply: %+v", reply)
	}
}

func TestPortalAnswerRejectsIncompleteStreams(t *testing.T) {
	for _, stream := range []string{
		"data: {\"type\":\"text-delta\",\"delta\":\"partial\"}\n",
		"data: {\"type\":\"text-delta\",\"delta\":\"partial\"}\ndata: {\"type\":\"error\"}\ndata: [DONE]\n",
		"data: [DONE]\n",
	} {
		if text, err := portalAnswer(strings.NewReader(stream)); err == nil || text != "" {
			t.Fatalf("unexpected Portal Chat answer %q, %v", text, err)
		}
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
		_, _ = w.Write([]byte("data: {\"type\":\"text-delta\",\"delta\":\"回答\"}\n\ndata: [DONE]\n\n"))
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
	}, map[string]string{"community": server.URL, "other": server.URL})(bridge.Dependencies{
		DB: db, Adapter: adapter,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer feature.Close()
	portal := feature.(*portalChat)
	mention := func(group, sender, id, ref, text string, want []string, reply string) {
		t.Helper()
		portal.AdmitMention(bridge.Event{
			Group: group, Sender: sender, ID: id, Reference: ref, Quoted: ref != "", Mentioned: true,
		}, group, text)
		waitForPortalIdle(t, portal)
		// Exercise conversation selection independently of the rate window.
		if _, err := db.Exec("UPDATE portal_queue SET started=? WHERE finished IS NOT NULL", time.Now().Add(-time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if len(requests) != 0 {
			wantEffort := "low"
			if id == "11" {
				wantEffort = "high"
			}
			if got := <-requests; !slices.Equal(got.messages, want) || got.effort != wantEffort {
				t.Errorf("%s request = %+v, want messages %v and effort %s", id, got, want, wantEffort)
			}
		} else if want != nil {
			t.Errorf("%s did not reach Portal Chat", id)
		}
		if len(adapter.replies) == 0 {
			if reply != "" {
				t.Errorf("%s received no QQ reply", id)
			}
		} else if got := <-adapter.replies; got.Content != reply || got.Group != group || got.ID != id {
			t.Errorf("%s QQ reply = %+v, want %q", id, got, reply)
		}
	}
	mention("community", "A", "1", "", "怎么绑定？", []string{"user:怎么绑定？"}, "回答")
	mention("community", "B", "2", "ref-1", "失败怎么办？", nil, portalMissingContext.zh)
	mention("other", "A", "3", "ref-1", "失败怎么办？", nil, portalMissingContext.zh)
	mention("community", "A", "4", "ref-1", "绑定", nil, "")
	mention("community", "A", "5", "ref-1", "失败怎么办？",
		[]string{"user:怎么绑定？", "assistant:回答", "user:失败怎么办？"}, "回答")
	mention("community", "A", "6", "", "接着问：还有别的方法吗？",
		[]string{"user:怎么绑定？", "assistant:回答", "user:失败怎么办？", "assistant:回答", "user:还有别的方法吗？"}, "回答")
	mention("community", "A", "7", "ref-1", "绑定有什么用？",
		[]string{"user:怎么绑定？", "assistant:回答", "user:绑定有什么用？"}, "回答")
	mention("community", "A", "8", "", "继续问：还有什么？", nil, portalAmbiguousContext.zh)
	mention("community", "A", "9", "ref-6", "还有呢？",
		[]string{"user:怎么绑定？", "assistant:回答", "user:失败怎么办？", "assistant:回答", "user:还有别的方法吗？", "assistant:回答", "user:还有呢？"}, "回答")
	mention("community", "A", "10", "ref-1", "第一问说了什么？", nil, portalMissingContext.zh)
	mention("community", "B", "11", "", "请深度思考：服务器地址是什么？", []string{"user:请深度思考：服务器地址是什么？"}, "回答")
	mention("community", "B", "12", "ref-11", "还有别的地址吗？",
		[]string{"user:请深度思考：服务器地址是什么？", "assistant:回答", "user:还有别的地址吗？"}, "回答")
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

func TestPortalTopicSerializesTurnsAndExpiresAfterLastReply(t *testing.T) {
	var topics portalTopics
	now := time.Unix(1000, 0)
	event := bridge.Event{Group: "community", Sender: "A"}
	topic, hint := topics.begin(event, "first", false, now)
	if topic == nil || hint != nil {
		t.Fatal("first question failed to open a topic")
	}
	if _, hint := topics.begin(event, "while-busy", true, now); hint != &portalBusy {
		t.Fatalf("in-flight topic was not kept exclusive: %v", hint)
	}
	topics.finish(topic, "first", portalTurn{answer: "回答", reference: "ref"}, now)

	beforeExpiry := now.Add(portalTopicLifetime - time.Second)
	if got, hint := topics.begin(event, "failed-follow-up", true, beforeExpiry); got != topic || hint != nil {
		t.Fatalf("follow-up failed to reopen the topic: %v", hint)
	}
	topics.finish(topic, "failed-follow-up", portalTurn{}, beforeExpiry)
	if len(topic.turns) != 1 || topic.turns[0].answer != "回答" {
		t.Fatal("failed turn changed the visible history")
	}
	quoted := bridge.Event{Group: event.Group, Sender: event.Sender, Quoted: true, Reference: "ref"}
	if got, hint := topics.begin(quoted, "expired", true, now.Add(portalTopicLifetime)); got != nil || hint != &portalMissingContext {
		t.Fatalf("expired quote resolved: %v, %v", got, hint)
	}

	failed, hint := topics.begin(event, "failed-new", false, now)
	if failed == nil || hint != nil {
		t.Fatal("failed to reserve new topic")
	}
	topics.finish(failed, "failed-new", portalTurn{}, now)
	if got, hint := topics.begin(event, "after-failure", true, now); got != nil || hint != &portalMissingContext {
		t.Fatalf("failed first reply created history: %v, %v", got, hint)
	}
}
