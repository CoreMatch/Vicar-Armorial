package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CoreMatch/Vicar/bridgeapi"
)

func TestPortalSummaryClientAuthenticatesAndVerifiesResult(t *testing.T) {
	for _, tc := range []struct {
		name, scope, summary, finish string
		want                         bool
	}{
		{"complete", "topic", strings.Repeat("memory ", 100), "stop", true},
		{"unchanged empty", "topic", "", "stop", true},
		{"scope mismatch", "group", "memory", "stop", false},
		{"truncated", "topic", "memory", "length", false},
		{"incomplete SSE", "topic", "memory", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request portalSummaryRequest
				err := bridgeapi.Decode(r.Body, 32768, &request)
				if err != nil || request.Purpose != "summary" || request.Scope != "topic" ||
					len(request.Turns) != 1 || r.Header.Get("Authorization") != "Bearer fixture-secret" ||
					r.Header.Get("Accept-Language") != "zh-CN" {
					t.Errorf("unexpected summary request: %+v, error = %v", request, err)
				}
				result, _ := json.Marshal(map[string]string{"scope": tc.scope, "summary": tc.summary})
				chunk, _ := json.Marshal(map[string]string{"type": "text-delta", "delta": string(result)})
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\n\n", chunk)
				if tc.finish != "" {
					fmt.Fprintf(w, "data: {\"type\":\"finish\",\"finishReason\":%q}\n\n", tc.finish)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer server.Close()
			p := &portalChat{client: bridgeapi.Client(time.Second), summaryToken: "fixture-secret"}
			got, err := p.summarize(context.Background(), server.URL, "zh-CN", portalSummaryRequest{
				Purpose: "summary", Scope: "topic",
				Turns: []portalSummaryTurn{{Speaker: "Lin", Question: "Question", Answer: "Answer"}},
			})
			if (err == nil) != tc.want || (tc.want && got != tc.summary) {
				t.Fatalf("unexpected client result: %q, %v", got, err)
			}
		})
	}
}

func TestPortalSummaryScopeWatermarksAndHistoricalFork(t *testing.T) {
	ctx := context.Background()
	p := &portalChat{ctx: ctx}
	topic := portalTopic{ID: portalMainTopic}
	now := time.Now().Add(-time.Minute)
	for i := range 16 {
		id := fmt.Sprint(i)
		topic.add(portalTurn{ID: id, Question: "question " + id, Answer: "answer " + id, Reference: "ref-" + id}, "sender",
			now.Add(time.Duration(i)*time.Millisecond))
	}
	if err := p.topics.save(ctx, "community", topic); err != nil {
		t.Fatal(err)
	}
	base := portalSummary{}
	_, source, err := summaryBatch(topic, base, "topic")
	if err != nil || len(source) != 8 || source[0].ID != "0" || source[7].ID != "7" {
		t.Fatalf("bad initial source: %+v, %v", source, err)
	}
	if err := p.commitCheckpoint("community", "topic", topic.ID, base, source, "topic details"); err != nil {
		t.Fatal(err)
	}
	if err := p.commitCheckpoint("community", "topic", topic.ID, base, source, "invalid old overwrite"); err != nil {
		t.Fatal(err)
	}
	topics, err := p.topics.load(ctx, "community", time.Now())
	if err != nil || len(topics[topic.ID].Turns) != 16 {
		t.Fatalf("topic checkpoint pruned turns still required by group scope: %v", err)
	}
	if err := p.commitCheckpoint("community", "group", topic.ID, base, source, "group background"); err != nil {
		t.Fatal(err)
	}
	topics, err = p.topics.load(ctx, "community", time.Now())
	if err != nil || len(topics[topic.ID].Turns) != 12 || topics[topic.ID].Turns[0].ID != "4" {
		t.Fatalf("checkpoint did not maintain the recent window: %+v, %v", topics[topic.ID], err)
	}
	base, err = p.topics.loadSummary(ctx, "community", "topic", topic.ID)
	if err != nil || base.Text != "topic details" || base.Revision != 1 {
		t.Fatalf("stale completion changed memory: %+v, %v", base, err)
	}
	_, source, err = summaryBatch(topics[topic.ID], base, "topic")
	if err != nil || len(source) != 8 || source[0].ID != "8" {
		t.Fatalf("did not resume at the next unprocessed turn: %+v, %v", source, err)
	}

	old := portalRoute{Topic: "fork-old", ForkTopic: topic.ID, ForkEpoch: topic.Epoch, ForkAt: "5"}
	oldTopic, _ := portalContext(topics, old)
	oldMemory, err := p.contextSummaries(ctx, "community", old, oldTopic)
	if err != nil || oldMemory.valid || strings.Contains(oldMemory.text(), "details") || strings.Contains(oldMemory.text(), "background") {
		t.Fatalf("a historical quote received later context: %+v, %v", oldMemory, err)
	}
	newer := portalRoute{Topic: "fork-new", ForkTopic: topic.ID, ForkEpoch: topic.Epoch, ForkAt: "9"}
	newerTopic, _ := portalContext(topics, newer)
	memory, err := p.contextSummaries(ctx, "community", newer, newerTopic)
	if err != nil || !memory.valid || memory.topic != "topic details" || memory.group != "group background" {
		t.Fatalf("valid historical memory not included: %+v, %v", memory, err)
	}
}
