package bot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

type portalTestPage struct {
	group, anchor, text, button string
	interaction                 bool
	sequence                    int
}

type portalTestPageAdapter struct {
	portalTestAdapter
	click func(context.Context, string, string, string) (int, func(context.Context))
	mu    sync.Mutex
	sent  []portalTestPage
	fail  string
}

func (a *portalTestPageAdapter) SetPortalPageHandler(handler func(context.Context, string, string, string) (int, func(context.Context))) {
	a.click = handler
}

func (a *portalTestPageAdapter) SendPortalPage(_ context.Context, group, anchor string, interaction bool, sequence int, text, button, _ string) (bridge.Delivery, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail == anchor && sequence == 2 {
		return bridge.Delivery{Status: "failed", Code: "test_interruption"}, ""
	}
	a.sent = append(a.sent, portalTestPage{group, anchor, text, button, interaction, sequence})
	return bridge.Delivery{Status: "delivered"}, "test-reference"
}

func (a *portalTestPageAdapter) take(t *testing.T, anchor string, interaction bool, out *strings.Builder) string {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	var button string
	for i, part := range a.sent {
		if part.group != "group" || part.anchor != anchor || part.interaction != interaction ||
			part.sequence < i+1 || part.sequence > 5 || !utf8.ValidString(part.text) || len(part.text) > portalPageBytes {
			t.Fatalf("invalid QQ page, payload %d bytes, sequence %d", len(part.text), part.sequence)
		}
		if button != "" {
			t.Fatal("unexpected send after a continuation button")
		}
		out.WriteString(part.text)
		button = part.button
	}
	a.sent = nil
	return button
}

func TestQQPortalPagePreservesEachByteAcrossClicks(t *testing.T) {
	long := strings.Repeat(" 中文🙂\n\t[S12] ** \\ ", 70_000) + "末尾 🚀\n "
	shell := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Portal-PyBot-Only", "true")
		frame := func(data string) { fmt.Fprintf(w, "data: %s\n\n", data) }
		frame(`{"type":"data-pybot-experiment","data":{"enabled":true}}`)
		frame(`{"type":"data-pybot-faq","data":{"fragment":0,"text":"FAQ 原文"}}`)
		frame(`{"type":"data-pybot-faq","data":{"complete":true}}`)
		frame(`{"type":"data-pybot-round","data":{"round":1,"area":"meta","selected":0}}`)
		for n, begin := 0, 0; begin < len(long); n++ {
			end := begin + portalPageCut(long[begin:])
			// Go's %q uses escaped tabs/newlines, valid JSON for this fixture.
			frame(fmt.Sprintf(`{"type":"data-pybot-round","data":{"round":1,"area":"candidate","candidate":0,"fragment":%d,"text":%q}}`, n, long[begin:end]))
			frame(fmt.Sprintf(`{"type":"data-pybot-round","data":{"round":1,"area":"reply","fragment":%d,"text":%q}}`, n, long[begin:end]))
			begin = end
		}
		frame(`{"type":"data-pybot-round","data":{"round":1,"area":"end"}}`)
		for begin := 0; begin < len(long); {
			end := begin + portalPageCut(long[begin:])
			frame(fmt.Sprintf(`{"type":"text-delta","delta":%q}`, long[begin:end]))
			begin = end
		}
		frame(`{"type":"finish","finishReason":"stop"}`)
		frame("[DONE]")
	}))
	defer shell.Close()

	db, closeDB, err := bridgeapi.OpenSQLite(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	adapter := &portalTestPageAdapter{}
	makeFeature := func() *portalChat {
		t.Helper()
		f, err := withPortalChat(func(bridge.Dependencies) (bridge.Feature, error) {
			return portalTestFeature{}, nil
		}, map[string]string{"community": shell.URL}, portalSettings{})(bridge.Dependencies{DB: db, Adapter: adapter})
		if err != nil {
			t.Fatal(err)
		}
		return f.(*portalChat)
	}

	portal := makeFeature()
	defer func() { portal.Close() }()
	portal.AdmitMention(bridge.Event{Group: "group", ID: "mention", Sender: "user"}, "community", "超长回复实验")
	waitForPortalIdle(t, portal)
	var output strings.Builder
	first := adapter.take(t, "mention", false, &output)
	if first == "" {
		t.Fatal("missing initial continuation button")
	}
	if status, deliver := adapter.click(t.Context(), "another-group", "wrong-group", first); status == 0 || deliver != nil {
		t.Fatal("cross-group click accepted")
	}
	// Restart the feature and keep using the original visible button.
	portal.Close()
	portal = makeFeature()
	adapter.fail = "interrupted"
	status, deliver := adapter.click(t.Context(), "group", "interrupted", first)
	if status != 0 || deliver == nil {
		t.Fatalf("click after restart: %d", status)
	}
	if status, second := adapter.click(t.Context(), "group", "busy", first); status == 0 || second != nil {
		t.Fatal("concurrent click claimed the same cursor")
	}
	deliver(t.Context())
	if button := adapter.take(t, "interrupted", true, &output); button != "" {
		t.Fatal("unexpected acknowledgement for incomplete page")
	}
	if status, deliver := adapter.click(t.Context(), "group", "interrupted", first); status == 0 || deliver != nil {
		t.Fatal("replayed event accepted")
	}
	for n, button := 0, first; button != ""; n++ {
		if n > 750 {
			t.Fatal("pagination did not terminate")
		}
		event := fmt.Sprintf("click-%d", n)
		current := button
		status, deliver := adapter.click(t.Context(), "group", event, current)
		if status != 0 || deliver == nil {
			t.Fatalf("page %d: %d", n, status)
		}
		deliver(t.Context())
		button = adapter.take(t, event, true, &output)
		if status, deliver := adapter.click(t.Context(), "group", event+"-duplicate", current); status == 0 || deliver != nil {
			t.Fatalf("old button remained live for page %d", n)
		}
	}

	want := "FAQ\nFAQ 原文PyBot · 思考过程 · 1\n1 ✓\n" + long + "\n\nPyBot · 正文\n" + long
	if output.String() != want {
		t.Fatalf("assembled %d bytes, expected exactly %d", output.Len(), len(want))
	}
	if len(long) <= 1<<20 {
		t.Fatal("fixture must exceed one MiB in both the candidate and answer")
	}
}
