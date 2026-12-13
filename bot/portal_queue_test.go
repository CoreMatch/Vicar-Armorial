package bot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
	enqueue("3", "B", "B")
	enqueue("1", "C", "C")
	first := claim(now, "1")
	// B can run in another group. C must wait behind A in group 1.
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
	finish(claim(now.Add(time.Minute+2*time.Second), "C"))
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
		_, _ = w.Write([]byte("data: {\"type\":\"text-delta\",\"delta\":\"回答\"}\n\ndata: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\ndata: [DONE]\n\n"))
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
	}, map[string]string{"community": server.URL}, portalSettings{})(bridge.Dependencies{DB: db, Adapter: adapter})
	if err != nil {
		t.Fatal(err)
	}
	defer feature.Close()
	p := feature.(*portalChat)
	for _, id := range []string{"A", "B", "C", "D"} {
		p.AdmitMention(bridge.Event{Group: "group-" + id, Sender: id, ID: id}, "community", "第一个问题")
	}
	timeout := time.After(5 * time.Second)
	for range 4 {
		select {
		case <-started:
		case <-timeout:
			t.Fatal("four independent groups did not run in parallel")
		}
	}
	p.AdmitMention(bridge.Event{Group: "group-A", Sender: "E", ID: "E"}, "community", "另一个问题")
	p.AdmitMention(bridge.Event{Group: "group-A", Sender: "A", ID: "A2"}, "community", "接着问：还有呢？")
	var pending int
	if err := db.QueryRow("SELECT count(*) FROM portal_queue WHERE started IS NULL").Scan(&pending); err != nil || pending != 2 {
		t.Fatalf("expected two waiting questions, got %d, %v", pending, err)
	}
	close(release)
	waitForPortalIdle(t, p)
	if len(adapter.replies) != 6 || len(started) != 1 {
		t.Fatalf("queued questions were not answered: %d replies, %d requests after release", len(adapter.replies), len(started))
	}
}

func TestPortalQueuedQuotesUseAdmissionHeadAndDeliveredOrder(t *testing.T) {
	requests := make(chan []string, 5)
	waiting := make(chan struct{})
	release := make(chan struct{})
	timeout := time.After(5 * time.Second)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct {
				Parts []struct{ Text string }
			}
		}
		if err := bridgeapi.Decode(r.Body, 32768, &payload); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var messages []string
		for _, message := range payload.Messages {
			messages = append(messages, message.Parts[0].Text)
		}
		requests <- messages
		question := messages[len(messages)-1]
		if question == "B asks concurrently" {
			close(waiting)
			select {
			case <-r.Context().Done():
				return
			case <-release:
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"text-delta\",\"delta\":%q}\n\ndata: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\ndata: [DONE]\n\n", question+" answered")
	}))
	defer server.Close()
	db, closeDB, err := bridgeapi.OpenSQLite(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	adapter := portalTestAdapter{replies: make(chan bridge.Event, 5)}
	feature, err := withPortalChat(func(bridge.Dependencies) (bridge.Feature, error) {
		return portalTestFeature{}, nil
	}, map[string]string{"community": server.URL}, portalSettings{})(bridge.Dependencies{DB: db, Adapter: adapter})
	if err != nil {
		t.Fatal(err)
	}
	defer feature.Close()
	p := feature.(*portalChat)
	mention := func(sender, id, ref, text string) {
		p.AdmitMention(bridge.Event{Group: "group", Sender: sender, ID: id, Reference: ref, Quoted: ref != "", SenderName: "Same Name"}, "community", text)
	}
	requestText := func() string {
		t.Helper()
		select {
		case got := <-requests:
			return strings.Join(got, "\n")
		case <-timeout:
			t.Fatal("missing model request")
			return ""
		}
	}
	mention("private-A", "a", "", "Main starts")
	waitForPortalIdle(t, p)
	requestText()
	mention("private-B", "b", "ref-a", "B asks concurrently")
	select {
	case <-waiting:
	case <-timeout:
		t.Fatal("B never reached model")
	}
	b := requestText()
	mention("private-C", "c", "ref-a", "C asks next")
	mention("private-B", "b", "ref-a", "replayed event")
	close(release)
	waitForPortalIdle(t, p)
	c := requestText()
	if !strings.Contains(b, "Main starts answered") || !strings.Contains(c, "B asks concurrently answered") ||
		strings.Contains(c, "private-") || len(requests) != 0 {
		t.Fatalf("concurrent head admission did not preserve delivered order or speaker privacy: B=%q C=%q", b, c)
	}
	var nameA, nameB string
	for _, line := range strings.Split(c, "\n") {
		name, question, ok := strings.Cut(line, "] ")
		if !ok {
			continue
		}
		switch question {
		case "Main starts":
			nameA = name
		case "B asks concurrently":
			nameB = name
		}
	}
	if !strings.Contains(nameA, "Same Name") || !strings.Contains(nameB, "Same Name") || nameA == nameB {
		t.Fatalf("equal provider nicknames were not disambiguated: %q, %q", nameA, nameB)
	}
	mention("private-D", "d", "ref-a", "D forks from the old reply")
	waitForPortalIdle(t, p)
	d := requestText()
	if !strings.Contains(d, "Main starts answered") || strings.Contains(d, "B asks concurrently") || strings.Contains(d, "C asks next") {
		t.Fatalf("historical fork included later responses: %q", d)
	}
}

func TestPortalRecoversDeliveredReceiptWithoutRepeatingPassiveSend(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "receipt.sqlite")
	db, closeDB, err := bridgeapi.OpenSQLite(filename, portalQueueSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeDB() }()
	adapter := portalTestAdapter{replies: make(chan bridge.Event, 1)}
	p := &portalChat{db: db, ctx: context.Background(), adapter: adapter}
	event := bridge.Event{Group: "group", Sender: "A", ID: "id"}
	if err := p.enqueue(event, "community", "question"); err != nil {
		t.Fatal(err)
	}
	job, err := p.claim(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	job.answer, job.generated = "answer already delivered", true
	if err := p.prepareReply(job, portalRoute{Topic: portalMainTopic, Speaker: "Test speaker"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE portal_queue_state SET delivery='delivered', reference='provider-result', delivered=? WHERE id=?",
		time.Now().UnixNano(), job.id); err != nil {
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
	job, err = p.claim(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.process(job); err != nil {
		t.Fatal(err)
	}
	context, err := p.topics.load(p.ctx, event.Group, time.Now())
	turns := context[portalMainTopic].Turns
	if err != nil || len(turns) != 1 || turns[0].Reference != "provider-result" ||
		turns[0].Speaker != "Test speaker" || len(adapter.replies) != 0 {
		t.Fatalf("delivered reply not reconciled coherently: %+v, %v", turns, err)
	}
}
