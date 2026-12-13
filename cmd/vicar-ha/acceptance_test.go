package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
	"github.com/CoreMatch/Vicar/monitor"
)

type acceptanceAdapter struct {
	incoming chan bridge.Event
	passive  chan string
	active   chan string
}

func (a acceptanceAdapter) Name() string     { return "fixture" }
func (a acceptanceAdapter) Instance() string { return "fixture:isolated" }
func (a acceptanceAdapter) Ready() bool      { return true }
func (a acceptanceAdapter) Run(ctx context.Context, admit func(bridge.Event)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case event := <-a.incoming:
			admit(event)
		}
	}
}
func (a acceptanceAdapter) Send(ctx context.Context, group, text, replyID string) bridge.Delivery {
	if group != "fixture-group" {
		return bridge.Delivery{Status: "failed", Code: "wrong-test-destination"}
	}
	out := a.active
	if replyID != "" {
		out = a.passive
	}
	select {
	case out <- text:
		return bridge.Delivery{Status: "delivered"}
	case <-ctx.Done():
		return bridge.Delivery{Status: "unknown"}
	}
}

func TestHABusinessFailureThroughMonitorAndBridge(t *testing.T) {
	// All HTTP endpoints are loopback and the adapter only writes to test channels.
	var failing atomic.Bool
	targets := make(map[string]string, len(capabilities))
	for _, capability := range capabilities {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected HA probe method or authorization")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.URL.Path == "/health" {
				if capability == "join" || capability == "compat" {
					fmt.Fprint(w, `{"status":"ok"}`)
				} else {
					fmt.Fprint(w, `{"success":true,"data":{"status":"ok"}}`)
				}
				return
			}
			probe, ok := smoke[capability]
			if !ok || r.URL.RequestURI() != probe.path {
				t.Errorf("unexpected HA check for %s: %s", capability, r.URL.RequestURI())
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if failing.Load() && (capability == "profile" || capability == "join") {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(probe.status)
			switch capability {
			case "profile":
				fmt.Fprint(w, `{"error":"ProfileNotFoundException"}`)
			case "skins":
				fmt.Fprint(w, `{"success":true,"data":[]}`)
			case "compat":
				fmt.Fprint(w, `{"error":"user not found"}`)
			}
		}))
		t.Cleanup(server.Close)
		targets[capability] = server.URL
	}

	t.Setenv("VICAR_ACCEPT_TEST_COMMAND", strings.Repeat("c", 32))
	t.Setenv("VICAR_ACCEPT_TEST_PRODUCER", strings.Repeat("p", 32))
	t.Setenv("VICAR_ACCEPT_TEST_GROUP", "fixture-group")
	dir := t.TempDir()
	haListener, haURL := acceptanceListener(t, filepath.Join(dir, "ha.sqlite"))
	bridgeListener, bridgeURL := acceptanceListener(t, filepath.Join(dir, "bridge.sqlite"))
	adapter := acceptanceAdapter{
		incoming: make(chan bridge.Event, 1), passive: make(chan string, 8), active: make(chan string, 8),
	}
	startAcceptanceService(t, func(ctx context.Context) error {
		return bridge.Serve(ctx, bridge.Config{
			Listener: bridgeListener, Source: "urn:vicar:ha-acceptance",
			Services: map[string]bridge.Service{"ha": {
				CommandURL: haURL + "/v1/commands", CommandTokenEnv: "VICAR_ACCEPT_TEST_COMMAND",
				ProducerTokenEnv: "VICAR_ACCEPT_TEST_PRODUCER", Destinations: []string{"community"},
			}},
			Groups: map[string]bridge.Group{"community": {
				ExternalIDEnv: "VICAR_ACCEPT_TEST_GROUP", Locale: "zh-CN", Routes: map[string]string{"ha.status": "ha"},
			}},
		}, adapter, nil)
	})

	plan := checks(targets)
	for i := range plan {
		// Keep the real HTTP checks and use short sampling intervals for the fixture.
		plan[i].Interval = 900 * time.Millisecond
	}
	rendered := make(chan string, 8)
	startAcceptanceService(t, func(ctx context.Context) error {
		return monitor.Serve(ctx, monitor.Config{
			Listener: haListener, BridgeURL: bridgeURL, Destination: "community",
			CommandTokenEnv: "VICAR_ACCEPT_TEST_COMMAND", ProducerTokenEnv: "VICAR_ACCEPT_TEST_PRODUCER",
		}, monitor.Profile{
			Command: "ha.status", Capabilities: capabilities, Checks: plan, GroupWindow: 800 * time.Millisecond,
			Reply: reply, Notice: func(locale string, changes []monitor.Change, now time.Time) string {
				text := notice(locale, changes, now)
				rendered <- text
				return text
			},
		})
	})
	var next int
	assertReply := func(profile, join string) {
		t.Helper()
		deadline, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		for deadline.Err() == nil {
			next++
			event := bridge.Event{Group: "fixture-group", Sender: "fixture", ID: fmt.Sprint(next), Plain: true, Content: "/ha status"}
			select {
			case adapter.incoming <- event:
			case <-deadline.Done():
				t.Fatal("local bridge did not accept the next status command")
			}
			select {
			case got := <-adapter.passive:
				if strings.Contains(got, profile) && strings.Contains(got, join) &&
					strings.Contains(got, "Armorial 进程正常") && strings.Contains(got, "Armorial 签发未验证") {
					return
				}
			case <-time.After(time.Second):
				// Give the private listeners time to become ready on a slow test host.
			case <-deadline.Done():
			}
			time.Sleep(300 * time.Millisecond)
		}
		t.Fatalf("no group reply reported %q and %q with Armorial liveness", profile, join)
	}
	assertNotice := func(profile, join string) {
		t.Helper()
		select {
		case sent := <-adapter.active:
			select {
			case original := <-rendered:
				if sent != original || !strings.Contains(sent, profile) || !strings.Contains(sent, join) {
					t.Fatalf("expected one grouped notice with %q and %q, got %q", profile, join, sent)
				}
			default:
				t.Fatal("bridge sent an unrecorded notice")
			}
		case <-time.After(8 * time.Second):
			t.Fatalf("bridge did not deliver the expected notice for %s and %s", profile, join)
		}
	}
	assertReply("游戏档案查询正常", "进服查询正常")
	if len(rendered) != 0 || len(adapter.active) != 0 {
		t.Fatal("healthy startup announced a state change")
	}
	failing.Store(true)
	assertReply("游戏档案查询异常", "进服查询异常")
	assertNotice("游戏档案查询异常", "进服查询异常")

	failing.Store(false)
	assertReply("游戏档案查询正常", "进服查询正常")
	assertNotice("游戏档案查询已恢复", "进服查询已恢复")
	if len(rendered) != 0 || len(adapter.active) != 0 {
		t.Fatal("HA transition produced duplicate or per-check notices")
	}
}

func acceptanceListener(t *testing.T, database string) (bridgeapi.Listener, string) {
	t.Helper()
	socket, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := socket.Addr().(*net.TCPAddr)
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	return bridgeapi.Listener{Host: "127.0.0.1", Port: address.Port, Database: database}, "http://" + address.String()
}

func startAcceptanceService(t *testing.T, serve func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("local acceptance service: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Error("local acceptance service did not stop")
		}
	})
}
