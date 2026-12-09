package hub

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/apns"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/pushcrypto"
	"github.com/nwverse/persona/server/internal/relayproto"
)

// VisionOS Hub regression guardrails: lock in that visionOS clients work end-to-end across
// client_hello persistence, capability-driven card/tool-view/elicitation/todo-send-state routing,
// terminal_fit, and encrypted push registration without platform whitelists, while pinning
// current kind="iphone" push behavior until a dedicated visionos kind decision is made.

type visionOSSettingsStore struct {
	Store
	mu   sync.Mutex
	vals map[string][]byte
}

func (s *visionOSSettingsStore) Setting(_ context.Context, key string, out any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.vals[key]
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(b, out)
}

func (s *visionOSSettingsStore) PutSetting(_ context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vals[key] = b
	return nil
}

func TestVisionOSClientHelloAndAppPersistence(t *testing.T) {
	store := &visionOSSettingsStore{vals: map[string][]byte{}}
	h := newTestHub(t)
	h.store = store

	vision := &client{out: make(chan []byte, 16), role: roleFull, hub: h, device: "dev_vision"}
	h.onClientHello(vision, []byte(`{"type":"client_hello","platform":"visionos-app","version":"1.4.0+52","os":{"name":"visionOS","version":"26.0"}}`))
	// Extensions (like widgets) must not be tracked as standalone client apps, matching ios-widget.
	h.onClientHello(&client{out: make(chan []byte, 16), role: roleFull, hub: h, device: "dev_vision_widget"},
		[]byte(`{"platform":"visionos-widget","version":"1.4.0+52"}`))
	waitHelloWrites(t, h)

	list := h.clientAppList(context.Background())
	if len(list) != 1 {
		t.Fatalf("want only the visionOS app recorded, got %+v", list)
	}
	got := list[0]
	if got.Platform != "visionos" || got.Version != "1.4.0" || got.Build != "52" || got.OS != "visionOS 26.0" || got.Simulator || got.SeenAt.IsZero() {
		t.Fatalf("visionos app metadata = %+v", got)
	}

	// Marking as simulator persists across subsequent hellos and hub restarts.
	h.noteClientAppSimulator(vision, true)
	h.onClientHello(vision, []byte(`{"platform":"visionos-app","version":"1.4.1+53","os":{"name":"visionOS","version":"26.0"}}`))
	waitHelloWrites(t, h)

	again := newTestHub(t)
	again.store = store
	reloaded := again.clientAppList(context.Background())
	if len(reloaded) != 1 {
		t.Fatalf("after restart: %+v", reloaded)
	}
	want := assistantwire.ClientApp{Platform: "visionos", Version: "1.4.1", Build: "53", OS: "visionOS 26.0", Simulator: true}
	if reloaded[0].Platform != want.Platform || reloaded[0].Version != want.Version || reloaded[0].Build != want.Build ||
		reloaded[0].OS != want.OS || !reloaded[0].Simulator || reloaded[0].SeenAt.IsZero() {
		t.Fatalf("after restart = %+v, want %+v", reloaded[0], want)
	}

	parsed := parseRequestClient("visionos-app/1.4.1+53")
	if parsed.Platform != "visionos-app" || parsed.Version != "1.4.1+53" {
		t.Fatalf("parseRequestClient(visionos-app) = %+v", parsed)
	}
}

func TestVisionOSHubFeaturesAndCapabilityDrivenCompat(t *testing.T) {
	h := newTestHub(t)

	// Hub features advertised in wsHello must not gate visionOS-used capabilities behind a platform allowlist.
	helloFeatures := h.hello().Features
	for _, want := range []string{
		proto.FeatureTerminalFit,
		proto.FeatureToolViews,
		featureAgentMessageHold,
		proto.FeatureTodoSendState,
		"assistant_views",
		"assistant_html_bridge",
	} {
		if !slices.Contains(helloFeatures, want) {
			t.Fatalf("wsHello.Features missing %q: %v", want, helloFeatures)
		}
	}

	lat, lon := 37.3346, -122.0090
	toolView := wire.View{
		Fallback: "Apple Park",
		Sections: []wire.Section{{Items: []wire.Component{{
			Type:    wire.ComponentMap,
			Markers: []wire.MapMarker{{ID: "ap", Lat: &lat, Lon: &lon, Label: "Apple Park"}},
		}}}},
	}
	const closeoutReport = "### Persona work report\n\n- Status: done\n- Merged: yes\n- Deployed: n/a\n- Waiting: none\n\n---"
	items := []proto.Item{
		{ID: "a1", Seq: 1, Role: "assistant", Kind: proto.KindText, Text: ringReply},
		{ID: "a2", Seq: 2, Role: "assistant", Kind: proto.KindText, Text: "Summary.\n\n" + closeoutReport},
		{ID: "t1", Seq: 3, Role: "user", Kind: proto.KindToolResult, Text: "ok", ToolViews: []wire.View{toolView}},
		{ID: "f1", Seq: 4, Role: "assistant", Kind: proto.KindFold, Fold: &proto.Fold{
			Items: 2, Tools: 1, ThroughSeq: 3, ThroughID: "t1", ToolNames: []string{"map_lookup"}, Changes: []proto.FoldChange{},
			ToolViews: []proto.FoldToolView{{ItemID: "t1", ToolUseID: "u1", Tool: "map_lookup", View: toolView}},
		}},
	}

	// Two visionos-app clients: one with the current ring+closeout set (no tool_views yet) and one with tool_views enabled.
	currentVision := &client{
		out:    make(chan []byte, 4),
		subs:   map[[2]string]bool{{"m1", "s1"}: true},
		device: "dev_vision_current",
		meta: clientMeta{
			Platform: "visionos-app",
			Version:  "1.4.0+52",
			features: map[string]bool{
				featureCardRing:         true,
				featureMarkdownCloseout: true,
			},
		},
	}
	fullVision := &client{
		out:    make(chan []byte, 4),
		subs:   map[[2]string]bool{{"m1", "s1"}: true},
		device: "dev_vision_full",
		meta: clientMeta{
			Platform: "visionos-app",
			Version:  "1.4.1+53",
			features: map[string]bool{
				featureCardRing:         true,
				featureMarkdownCloseout: true,
				proto.FeatureToolViews:  true,
				featureAgentMessageHold: true,
			},
		},
	}
	addTestClient(h, currentVision, fullVision)
	h.itemsToSubscribers("m1", "s1", items, itemSpan{}, false)

	var currentEv, fullEv struct {
		Items []proto.Item `json:"items"`
	}
	if err := json.Unmarshal(<-currentVision.out, &currentEv); err != nil || len(currentEv.Items) != len(items) {
		t.Fatalf("currentVision event: err=%v items=%d", err, len(currentEv.Items))
	}
	if err := json.Unmarshal(<-fullVision.out, &fullEv); err != nil || len(fullEv.Items) != len(items) {
		t.Fatalf("fullVision event: err=%v items=%d", err, len(fullEv.Items))
	}

	// Both visionos-app clients get full ring cards and raw markdown closeout.
	for name, got := range map[string][]proto.Item{"currentVision": currentEv.Items, "fullVision": fullEv.Items} {
		if cards := cardsIn(t, got[0].Text); len(cards) != 1 || cards[0].Type != wire.PersonaCardKindRing {
			t.Fatalf("%s ring downgraded unexpectedly: %q", name, got[0].Text)
		}
		if got[1].Text != items[1].Text {
			t.Fatalf("%s closeout rewritten unexpectedly: %q", name, got[1].Text)
		}
	}
	// tool_views is strictly capability-gated: stripped when undeclared, preserved when declared.
	if len(currentEv.Items[2].ToolViews) != 0 || len(currentEv.Items[3].Fold.ToolViews) != 0 {
		t.Fatalf("visionos-app without tool_views received ToolViews: %+v", currentEv.Items)
	}
	if len(fullEv.Items[2].ToolViews) != 1 || len(fullEv.Items[3].Fold.ToolViews) != 1 {
		t.Fatalf("visionos-app with tool_views lost ToolViews: %+v", fullEv.Items)
	}

	// REST requestWants resolves capabilities for X-Persona-Client: visionos-app/... via connected WS or X-Persona-Features.
	wants := func(device, clientHeader, featuresHeaderVal, feature string) bool {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/m1/s1/items", nil)
		ctx := context.WithValue(r.Context(), principalKey{}, principal{ID: device, Role: roleFull})
		ctx = context.WithValue(ctx, requestClientKey{}, parseRequestClient(clientHeader))
		if featuresHeaderVal != "" {
			r.Header.Set(featuresHeader, featuresHeaderVal)
		}
		return h.requestWants(r.WithContext(ctx), feature)
	}
	if !wants("dev_vision_full", "visionos-app/1.4.1+53", "", proto.FeatureToolViews) {
		t.Fatal("visionos-app REST request did not inherit tool_views from matching WS connection")
	}
	if !wants("dev_vision_full", "visionos-app/1.4.1+53", "", featureAgentMessageHold) {
		t.Fatal("visionos-app REST request did not inherit agent_message_hold from matching WS connection")
	}
	if wants("dev_vision_current", "visionos-app/1.4.0+52", "", proto.FeatureToolViews) {
		t.Fatal("visionos-app without tool_views matched tool_views unexpectedly")
	}
	if !wants("dev_vision_header", "visionos-app/1.5.0+60", "elicitation, persona_card_ring, agent_message_hold, tool_views", featureAgentMessageHold) {
		t.Fatal("visionos-app X-Persona-Features header was not honored")
	}
}

func TestVisionOSElicitationAndTodoSendStateCapabilities(t *testing.T) {
	h := newTestHub(t)

	plainVision := &client{out: make(chan []byte, 32), role: roleFull, hub: h}
	capableVision := &client{out: make(chan []byte, 32), role: roleFull, hub: h}
	addTestClient(h, plainVision, capableVision)

	h.onClientHello(plainVision, []byte(`{"platform":"visionos-app","version":"1.4.0+52","features":["ws_notify"]}`))
	<-plainVision.out // ack
	if h.hasElicitationClient() {
		t.Fatal("visionos-app without elicitation should not enable hasElicitationClient")
	}

	h.onClientHello(capableVision, []byte(`{"platform":"visionos-app","version":"1.4.1+53","features":["elicitation","ws_notify","todo_send_state"]}`))
	<-capableVision.out // ack
	if !h.hasElicitationClient() {
		t.Fatal("visionos-app declaring elicitation must satisfy hasElicitationClient")
	}

	ix := proto.Interaction{
		ID: "ix_vision_1", MachineID: "test-machine", SessionID: "test-session", Kind: proto.IxElicitation,
		Summary: "Choose an option", ExpiresAt: time.Now().Add(time.Minute),
		Elicitation: &proto.Elicitation{Mode: "form", Message: "Choose an option"},
	}
	reportInteraction(t, h, ix)

	select {
	case raw := <-capableVision.out:
		var ev struct {
			Type        string            `json:"type"`
			Interaction proto.Interaction `json:"interaction"`
		}
		if err := json.Unmarshal(raw, &ev); err != nil || ev.Type != "interaction" || ev.Interaction.ID != ix.ID {
			t.Fatalf("unexpected elicitation event: %s (%v)", raw, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("visionos-app declaring elicitation missed live broadcast")
	}

	// Reconnecting visionos-app receives pending elicitation only after hello declares elicitation.
	reconnecting := &client{out: make(chan []byte, 8), role: roleFull, hub: h, device: "dev_vision_reconnect"}
	h.sendPendingInteractions(reconnecting, false)
	if len(reconnecting.out) != 0 {
		t.Fatal("pre-hello snapshot leaked elicitation to visionos-app")
	}
	h.onClientHello(reconnecting, []byte(`{"platform":"visionos-app","version":"1.4.1+53","features":["elicitation"]}`))
	<-reconnecting.out // ack
	if len(reconnecting.out) != 1 {
		t.Fatalf("visionos-app post-hello replay count = %d, want 1", len(reconnecting.out))
	}

	// REST GET /api/v1/interactions filters by declared elicitation capability on matching visionos-app version.
	for _, tc := range []struct {
		header string
		want   int
	}{
		{"visionos-app/1.4.0+52", 0},
		{"visionos-app/1.4.1+53", 1},
	} {
		r := httptest.NewRequest(http.MethodGet, "https://example.com/api/v1/interactions", nil)
		r.RemoteAddr = net.JoinHostPort(netip.AddrFrom4([4]byte{127, 0, 0, 1}).String(), "1234")
		r.Header.Set("Authorization", "Bearer "+h.cfg.Token)
		r.Header.Set("X-Persona-Client", tc.header)
		w := httptest.NewRecorder()
		h.routes().ServeHTTP(w, r)
		var body struct {
			Interactions []proto.Interaction `json:"interactions"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Interactions) != tc.want {
			t.Fatalf("REST %q: status=%d body=%s want=%d", tc.header, w.Code, w.Body.String(), tc.want)
		}
	}

	// todo_send_state reaches full visionos-app clients that declare it and skips those that do not.
	for len(plainVision.out) > 0 {
		<-plainVision.out
	}
	for len(capableVision.out) > 0 {
		<-capableVision.out
	}
	h.todoSendState("todo_1", "op_vision_1", proto.MessageSendDelivered)
	select {
	case raw := <-capableVision.out:
		var ev proto.TodoSendState
		if err := json.Unmarshal(raw, &ev); err != nil || ev.Type != proto.TodoSendStateEventType || ev.ClientOpID != "op_vision_1" || ev.State != proto.MessageSendDelivered {
			t.Fatalf("unexpected todo_send_state event: %s (%v)", raw, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("visionos-app declaring todo_send_state missed event")
	}
	if len(plainVision.out) != 0 {
		t.Fatalf("visionos-app without todo_send_state received unexpected event: %s", <-plainVision.out)
	}
}

func TestVisionOSTerminalFitWorksWithoutPlatformWhitelist(t *testing.T) {
	tn := newTermNode(t)
	tn.fits = true
	h, ctx := tn.hub, context.Background()

	vision := enClient()
	vision.meta.Platform = "visionos-app"
	vision.meta.Version = "1.4.1+53"
	web := enClient()
	web.meta.Platform = "web"

	h.terminalSubscribeFit(ctx, vision, "m1", "s1", "", 0, &termCtl{80, 28}, false, true)
	awaitMessages(t, vision, "fitted 80x28")
	h.terminalSubscribe(ctx, web, "m1", "s1", "", 0, nil, false)
	awaitMessages(t, web, "plain")

	if got := tn.await(t, 1); got[0] != "fit 80x28 takeover=false" {
		t.Fatalf("node got %q, want fit 80x28 takeover=false", got)
	}

	h.terms.mu.Lock()
	r := h.terms.relays[[2]string{"m1", "s1"}]
	driven := r != nil && r.controller == vision && r.synced != nil && r.fitted
	h.terms.mu.Unlock()
	if !driven {
		t.Fatal("visionos-app fitted terminal relay was not tracked as controller")
	}

	h.terminalUnsubscribe(vision, "m1", "s1")
	if got := tn.await(t, 2); got[1] != "plain" {
		t.Fatalf("after visionos-app left while web remained: %q", got)
	}
	awaitMessages(t, web, "plain")

	h.terminalDrop(web)
	if got := tn.await(t, 3); got[2] != "terminal.unwatch" {
		t.Fatalf("after last viewer left: %q", got)
	}
}

type visionOSRelaySink struct {
	key  *ecdh.PrivateKey
	mu   sync.Mutex
	seen []map[string]any
}

func (s *visionOSRelaySink) RoundTrip(r *http.Request) (*http.Response, error) {
	var req relayproto.PushRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, err
	}
	_ = r.Body.Close()
	ciphertext, err := base64.StdEncoding.DecodeString(req.Sealed)
	if err != nil {
		return nil, err
	}
	plain, err := pushcrypto.Open(s.key, ciphertext)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.seen = append(s.seen, map[string]any{
		"auth":         r.Header.Get("Authorization"),
		"type":         req.Type,
		"persona_wake": payload["persona_wake"],
	})
	s.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		Request:    r,
	}, nil
}

func (s *visionOSRelaySink) wakesFor(auth, reason string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, ev := range s.seen {
		if ev["auth"] == auth && ev["type"] == "background" && ev["persona_wake"] == reason {
			n++
		}
	}
	return n
}

// Locks current Vision Pro push registration behavior: PushRegistrar currently sends kind="iphone"
// with X-Persona-Client: visionos-app/... and receives HPKE-sealed relay/direct pushes, widget wakes,
// and background wakes without platform-specific rejection.
func TestVisionOSPushRegistrationLocksCurrentIPhoneKindBehavior(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestHub(t)
		key, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		sink := &visionOSRelaySink{key: key}
		h.push.relay = &http.Client{Transport: sink}
		pubKey := base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())

		body := `{"device_id":"vision-1","name":"Apple Vision Pro","kind":"iphone","apns_token":"aa11bb22","apns_env":"production","topic":"app.example","push_key":"` + pubKey + `","relay_url":"https://relay.example/relay","relay_grant":"grant-vision-1"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/devices", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer "+h.cfg.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Persona-Client", "visionos-app/1.4.0+52")
		w := httptest.NewRecorder()
		h.routes().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/devices: status=%d body=%s", w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode register response: %v", err)
		}
		pushInfo, _ := out["push"].(map[string]any)
		if pushInfo["route"] != "relay" || pushInfo["reason"] != nil {
			t.Fatalf("visionOS relay push route = %v, want route=relay reason=nil", pushInfo)
		}

		dev, ok := h.push.device("vision-1")
		if !ok {
			t.Fatal("vision-1 was not stored in pusher")
		}
		if dev.Kind != "iphone" {
			t.Fatalf("vision-1 kind = %q, want locked current kind \"iphone\"", dev.Kind)
		}

		// Listed in GET /api/v1/devices/push (not treated as settings-only).
		code, listed := call(t, h.routes(), http.MethodGet, "/api/v1/devices/push", h.cfg.Token, "")
		devices, _ := listed["devices"].([]any)
		if code != http.StatusOK || len(devices) != 1 {
			t.Fatalf("GET /api/v1/devices/push: %d %v", code, listed)
		}

		// Included in widgetDevices when widgets preference is enabled.
		prefs := devicePrefs(nil)
		prefs.Widgets = true
		if err := h.push.setPrefsBy("vision-1", "", prefs); err != nil {
			t.Fatal(err)
		}
		if got := h.push.widgetDevices(); !slices.Equal(got, []string{"vision-1"}) {
			t.Fatalf("widgetDevices() = %v, want [vision-1]", got)
		}

		// Included in wakeDevices under current kind="iphone" behavior (HPKE-sealed silent push reaches relay).
		h.push.wakeDevices("phone_tool", map[string]bool{"vision-1": true})
		synctest.Wait()
		if got := sink.wakesFor("Bearer grant-vision-1", "phone_tool"); got != 1 {
			t.Fatalf("relay wakes for vision-1 = %d, want 1", got)
		}

		// With a direct APNs client configured on the hub, the same device routes direct.
		h.push.direct = &apns.Client{}
		if r, ok := h.push.routeOfID("vision-1"); !ok || r.Route != "direct" || r.Reason != "" {
			t.Fatalf("direct route for vision-1 = %+v (ok=%v)", r, ok)
		}
	})
}
