package bot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

func TestPortalQueueKeepsOrderAndRateWindowAcrossRestart(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "portal.sqlite")
	db, closeDB, err := bridgeapi.OpenSQLite(filename, portalQueueSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeDB() }()
	p := &portalChat{db: db, ctx: context.Background(), adapter: portalTestAdapter{}}
	now := time.Now()
	enqueue := func(group, sender, id string) {
		t.Helper()
		if err := p.enqueue(bridge.Event{Group: group, Sender: sender, ID: id}, "community", "question "+id); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(at time.Time, id string) portalJob {
		t.Helper()
		job, err := p.claim(at)
		if err != nil || job.event.ID != id {
			t.Fatalf("claim got %q, %v, want %q", job.event.ID, err, id)
		}
		return job
	}
	finish := func(job portalJob) {
		t.Helper()
		if err := p.finishJob(job.id); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 7; i++ {
		enqueue(fmt.Sprint(i%2), "A", fmt.Sprint(i))
	}
	enqueue("1", "A", "1")
	enqueue("1", "B", "B")
	first := claim(now, "1")
	// Only B can run while A's head is in flight.
	finish(claim(now, "B"))
	if _, err := p.claim(now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("another A question ran concurrently: %v", err)
	}
	finish(first)
	for i := 2; i <= 4; i++ {
		finish(claim(now.Add(time.Duration(i-1)*time.Second), fmt.Sprint(i)))
	}
	fifth := claim(now.Add(4*time.Second), "5")
	if _, err := db.Exec("UPDATE portal_queue SET answer=? WHERE id=?", "prepared answer", fifth.id); err != nil {
		t.Fatal(err)
	}
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}
	db, closeDB, err = bridgeapi.OpenSQLite(filename, portalQueueSchema)
	if err != nil {
		t.Fatal(err)
	}
	p.db = db
	if resumed := claim(now.Add(5*time.Second), "5"); resumed.answer != "prepared answer" {
		t.Fatalf("staged reply did not survive restart: %+v", resumed)
	}
	finish(fifth)
	if _, err := p.claim(now.Add(time.Minute - time.Millisecond)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("sixth question bypassed the rate window: %v", err)
	}
	finish(claim(now.Add(time.Minute), "6"))
	finish(claim(now.Add(time.Minute+time.Second), "7"))
	var retained int
	if err := db.QueryRow("SELECT count(*) FROM portal_queue WHERE question<>'' OR answer<>''").Scan(&retained); err != nil || retained != 0 {
		t.Fatalf("completed questions retained content: %d, %v", retained, err)
	}
}

func TestPortalQueuesWhenAllWorkersAreBusy(t *testing.T) {
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-r.Context().Done():
			return
		case <-release:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"text-delta\",\"delta\":\"回答\"}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	db, closeDB, err := bridgeapi.OpenSQLite(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	adapter := portalTestAdapter{replies: make(chan bridge.Event, 6)}
	feature, err := withPortalChat(func(bridge.Dependencies) (bridge.Feature, error) {
		return portalTestFeature{}, nil
	}, map[string]string{"community": server.URL})(bridge.Dependencies{DB: db, Adapter: adapter})
	if err != nil {
		t.Fatal(err)
	}
	defer feature.Close()
	p := feature.(*portalChat)
	for _, id := range []string{"A", "B", "C", "D"} {
		p.AdmitMention(bridge.Event{Group: "group", Sender: id, ID: id}, "community", "第一个问题")
	}
	timeout := time.After(5 * time.Second)
	for range 4 {
		select {
		case <-started:
		case <-timeout:
			t.Fatal("four independent senders did not run in parallel")
		}
	}
	p.AdmitMention(bridge.Event{Group: "group", Sender: "E", ID: "E"}, "community", "另一个问题")
	p.AdmitMention(bridge.Event{Group: "group", Sender: "A", ID: "A2"}, "community", "接着问：还有呢？")
	var pending int
	if err := db.QueryRow("SELECT count(*) FROM portal_queue WHERE started IS NULL").Scan(&pending); err != nil || pending != 2 {
		t.Fatalf("expected two waiting questions, got %d, %v", pending, err)
	}
	close(release)
	waitForPortalIdle(t, p)
	if len(adapter.replies) != 6 || len(started) != 2 {
		t.Fatalf("queued questions were not answered: %d replies, %d requests after release", len(adapter.replies), len(started))
	}
}
