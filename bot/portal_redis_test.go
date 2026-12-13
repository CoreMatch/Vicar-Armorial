package bot

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestPortalRedisRestartAndIndependentExpiry(t *testing.T) {
	raw := os.Getenv("VICAR_TEST_REDIS_URL")
	if raw == "" {
		t.Skip("set VICAR_TEST_REDIS_URL to an isolated test Redis instance")
	}
	options, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal("invalid Redis test URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	key := "vicar:test:" + time.Now().Format("150405.000000000")
	client := redis.NewClient(options)
	before := &portalTopics{redis: client, key: key}
	group := "community"
	now := time.Now()
	old := portalTopic{ID: portalMainTopic}
	old.add(portalTurn{ID: "old", Question: "old question", Answer: "old answer", Reference: "old-reference"}, "A",
		now.Add(-portalTopicLifetime+700*time.Millisecond))
	if err := before.save(ctx, group, old); err != nil {
		t.Fatal(err)
	}
	newer := portalTopic{ID: "branch"}
	newer.add(portalTurn{ID: "new", Question: "new question", Answer: "new answer", Reference: "new-reference"}, "B", now)
	if err := before.save(ctx, group, newer); err != nil {
		t.Fatal(err)
	}
	if err := before.saveSummary(ctx, group, "topic", old.ID, portalSummary{Text: "retained main memory", Head: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := before.saveSummary(ctx, group, "group", old.ID, portalSummary{Text: "retained group background", Head: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	// Reconstruct the bridge's memory adapter without carrying local state.
	client = redis.NewClient(options)
	defer client.Close()
	after := &portalTopics{redis: client, key: key}
	groupKey := after.groupKey(group)
	defer client.Del(context.WithoutCancel(ctx), groupKey+":topics", groupKey+":topic:"+old.ID,
		groupKey+":topic:"+newer.ID, after.summaryKey(group, "topic", old.ID), after.summaryKey(group, "topic", newer.ID),
		after.summaryKey(group, "group", old.ID))
	active, err := after.load(ctx, group, time.Now())
	if err != nil || len(active[old.ID].Turns) != 1 || active[old.ID].Turns[0].Reference != "old-reference" ||
		!active[old.ID].Participants["A"] || !active[newer.ID].Participants["B"] {
		t.Fatalf("unexpired topics not restored: %v", err)
	}
	branch := active[newer.ID]
	first := portalSummary{Text: "accepted checkpoint", Head: "new", Through: branch.LastReply, Revision: 1}
	if wrote, err := after.commitSummary(ctx, group, "topic", branch.ID, portalSummary{}, branch.Turns, first); err != nil || !wrote {
		t.Fatalf("Redis did not commit the current checkpoint: wrote=%t, %v", wrote, err)
	}
	first.Text = "stale checkpoint"
	if wrote, err := after.commitSummary(ctx, group, "topic", branch.ID, portalSummary{}, branch.Turns, first); err != nil || wrote {
		t.Fatalf("Redis accepted stale checkpoint: wrote=%t, %v", wrote, err)
	}
	for {
		exists, err := client.Exists(ctx, groupKey+":topic:"+old.ID).Result()
		if err != nil {
			t.Fatal(err)
		}
		if exists == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	active, err = after.load(ctx, group, time.Now())
	if err != nil || len(active) != 1 || len(active[newer.ID].Turns) != 1 || active[newer.ID].Turns[0].Reference != "new-reference" {
		t.Fatalf("old raw topic still visible or new topic lost: %v", err)
	}
	for scope, expected := range map[string]string{"topic": "retained main memory", "group": "retained group background"} {
		summary, err := after.loadSummary(ctx, group, scope, old.ID)
		if err != nil || summary.Text != expected {
			t.Fatalf("lost %s memory after raw expiry: %+v, %v", scope, summary, err)
		}
	}
}
