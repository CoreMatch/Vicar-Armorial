package community

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

type testAdapter struct {
	sent     chan string
	platform string
}

func (a testAdapter) Name() string                                { return a.platform }
func (testAdapter) Instance() string                              { return "app" }
func (testAdapter) Ready() bool                                   { return true }
func (testAdapter) Run(context.Context, func(bridge.Event)) error { return nil }
func (a testAdapter) Send(_ context.Context, _, text, _ string) bridge.Delivery {
	a.sent <- text
	return bridge.Delivery{Status: "delivered"}
}

func TestExistingBindingAndNewBindingWorkflow(t *testing.T) {
	for _, platform := range []string{"qq", "telegram", "discord"} {
		t.Run(platform, func(t *testing.T) { testBinding(t, platform) })
	}
}
func testBinding(t *testing.T, platform string) {
	prefix, api := "#", "https://armorial.example/vicar"
	if platform != "qq" {
		prefix += platform + "."
		api += "/" + platform
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			if r.Header.Get("Authorization") != "Bearer user" {
				w.WriteHeader(401)
				return
			}
			bridgeapi.Success(w, 200, map[string]any{"uid": 19, "username": "Tester"})
		case "/player/profile":
			bridgeapi.Success(w, 200, map[string]any{"profile": map[string]string{"id": "00000000-0000-0000-0000-000000000019"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	db, closeDB, err := bridgeapi.OpenSQLite(":memory:", accountSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if _, err := db.Exec("INSERT INTO qq_binding VALUES ('app','existing',8,'Existing',NULL)"); err != nil {
		t.Fatal(err)
	}
	mux := bridgeapi.Mux(func() bool { return true })
	adapter := testAdapter{platform: platform, sent: make(chan string, 10)}
	deps := bridge.Dependencies{Mux: mux, DB: db, Adapter: adapter, Groups: map[string]bridge.Group{"community": {Locale: "en"}}}
	c, err := open(deps, &AccountsConfig{PanelURL: "https://armorial.example/vicar", ArmorialURL: upstream.URL, YggdrasilURL: upstream.URL}, map[string]string{"community": "chat"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	old, err := c.getBinding(db, "existing")
	if err != nil || old.uid != 8 {
		t.Fatalf("legacy binding: %+v %v", old, err)
	}

	call := func(method, path, token, body string, want int) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d, want %d: %s", path, w.Code, want, w.Body)
		}
		return w
	}
	link, err := c.start("new", "community", "en")
	if err != nil {
		t.Fatal(err)
	}
	_, ticket, found := strings.Cut(link, "https://armorial.example/vicar"+prefix)
	if _, base := c.panelLinks(); base != api || !found {
		t.Fatal(link, base)
	}
	result := call("POST", "/v1/bindings/claim", "user", `{"ticket":"`+ticket+`","short_code":true}`, 200)
	var claim struct{ Data struct{ Confirmation string } }
	if err := json.Unmarshal(result.Body.Bytes(), &claim); err != nil {
		t.Fatal(err)
	}
	code := claim.Data.Confirmation
	if !codePattern.MatchString(code) {
		t.Fatalf("invalid confirmation %q", code)
	}
	if message, err := c.confirm("existing", "community", code); err != nil || message != "invalidCodeLinked" {
		t.Fatalf("confirmation from a different sender: %s, %v", message, err)
	}
	if message, err := c.confirm("new", "community", code); err != nil || message != "bindingComplete" {
		t.Fatalf("confirm: %s, %v", message, err)
	}
	call("POST", "/v1/bindings/claim", "user", `{"ticket":"`+ticket+`"}`, 404)
	call("POST", "/v1/chat/community/deliveries", "chat", `{"players":["Steve"]}`, 200)
	bound, err := c.getBinding(db, "new")
	if err != nil {
		t.Fatal(err)
	}
	link, err = c.chatCommand("community", "new", bound, "whisper", "Steve", "en")
	if err != nil {
		t.Fatal(err)
	}
	_, ticket, _ = strings.Cut(link, prefix+"whisper.")
	call("POST", "/v1/chat/whispers", "user", `{"ticket":"`+ticket+`","text":"hello"}`, 202)
	batch := call("POST", "/v1/chat/community/deliveries", "chat", `{"players":["Steve"]}`, 200)
	var pollResponse struct {
		Data struct{ Messages []chatMessage }
	}
	if err := json.Unmarshal(batch.Body.Bytes(), &pollResponse); err != nil {
		t.Fatal(err)
	}
	messages := pollResponse.Data.Messages
	if len(messages) != 1 || messages[0].ID == "" || messages[0].Target == nil ||
		*messages[0].Target != "Steve" || messages[0].Text != "hello" || messages[0].Sender != "Tester" {
		t.Fatalf("unexpected deliveries: %+v", messages)
	}
	call("POST", "/v1/chat/whispers", "user", `{"ticket":"`+ticket+`","text":"repeat"}`, 404)
	call("DELETE", "/v1/bindings/me", "user", "", 200)
	bound, err = c.getBinding(db, "new")
	if err != nil || bound.uid != 0 {
		t.Fatalf("binding still present: %+v %v", bound, err)
	}
}

func TestRenderKeepsRotatingLegacySkins(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 64, 32))
	for y := range 32 {
		for x := range 64 {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 4), G: uint8(y * 8), B: 128, A: 255})
		}
	}
	var texture bytes.Buffer
	if err := png.Encode(&texture, img); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := render(ctx, texture.Bytes(), "auto", nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Image) != 32 || decoded.Delay[0] != 16 || decoded.Config.Width != 128 ||
		decoded.Config.Height != 144 || decoded.LoopCount != 0 {
		t.Fatalf("unexpected GIF size or animation settings: %d frames, %+v", len(decoded.Image), decoded.Config)
	}
}

func TestCapeWithNonstandardDimensions(t *testing.T) {
	var skin, cape bytes.Buffer
	if err := png.Encode(&skin, image.NewNRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	cloak := image.NewNRGBA(image.Rect(0, 0, 33, 41))
	for y := range 41 {
		for x := range 33 {
			cloak.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
		}
	}
	if err := png.Encode(&cape, cloak); err != nil {
		t.Fatal(err)
	}
	gifBytes, err := render(context.Background(), skin.Bytes(), "auto", cape.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := gif.DecodeAll(bytes.NewReader(gifBytes))
	if err != nil {
		t.Fatal(err)
	}
	back := rendered.Image[len(rendered.Image)/2]
	for _, palette := range back.Palette {
		r, g, b, _ := palette.RGBA()
		if r > 45000 && g == 0 && b == 0 {
			return
		}
	}
	t.Fatal("cape texture was missing from the back view")
}
