package bot

import (
	"context"
	"testing"

	"github.com/CoreMatch/Vicar/bridge"
)

func TestPortalTopicShadowCandidateTakesOnlyGroupTopics(t *testing.T) {
	topics := map[string]portalTopic{
		portalMainTopic: {ID: portalMainTopic, Turns: []portalTurn{{Question: "Minecraft login times out on the Velocity server."}}},
		"skins":         {ID: "skins", Turns: []portalTurn{{Question: "Armorial profile lookup failed. Is the skin preview available?"}}},
		"telegram":      {ID: "telegram", Turns: []portalTurn{{Question: "Telegram bridge stopped sending animated GIF previews."}}},
	}
	for _, tc := range []struct {
		question string
		result   portalShadowResult
		topic    string
	}{
		{"Does the Minecraft login work on the Velocity server?", shadowMain, portalMainTopic},
		{"How can Armorial profile lookup make skin preview available?", shadowBranch, "skins"},
		{"Can the Telegram bridge send animated GIFs now?", shadowBranch, "telegram"},
		{"Explain Mandarin learning exercises", shadowNew, ""},
		{"Is it done?", shadowUncertain, ""},
		{"Can the Discord gateway reconnect?", shadowNew, ""},
		{"Minecraft login or Telegram bridge?", shadowUncertain, ""},
	} {
		choice := classifyPortalTopic(context.Background(), tc.question, topics)
		if choice.Result != tc.result || choice.Topic != tc.topic {
			t.Errorf("shadow %q = %+v, want %s %s", tc.question, choice, tc.result, tc.topic)
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := classifyPortalTopic(cancelled, "Minecraft Velocity server login", topics); got.Result != shadowUncertain {
		t.Fatalf("expired classification selected %+v", got)
	}

	// The accepted phase-one route stays unchanged even when the model candidate disagrees.
	event := bridge.Event{Sender: "visitor"}
	if got := selectPortalRoute(topics, event, "id", "visitor", "", ordinaryQuestion); got.Topic != portalMainTopic {
		t.Fatalf("shadow candidate changed live admission: %+v", got)
	}
}

func TestPortalTopicShadowRecognizesChineseSharedTerms(t *testing.T) {
	topics := map[string]portalTopic{
		portalMainTopic: {ID: portalMainTopic, Turns: []portalTurn{{Question: "群服互喊什么时候上线"}}},
		"skins":         {ID: "skins", Turns: []portalTurn{{Question: "我的皮肤预览已经加载完成"}}},
	}
	choice := classifyPortalTopic(context.Background(), "皮肤预览会不会重新加载", topics)
	if choice.Result != shadowBranch || choice.Topic != "skins" {
		t.Fatalf("Chinese branch choice = %+v", choice)
	}
}
