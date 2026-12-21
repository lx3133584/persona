package hub

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/bus"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/payloadmetrics"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestHealthPayloadMetricsLoopbackPublicAndOldManagerDegradation(t *testing.T) {
	t.Setenv(payloadmetrics.EnvVar, "1")
	h := newTestHub(t)
	h.ensurePayloadMetrics().RecordSessionItemsHTTP("ios", "turns_2", 300<<10, 12)

	// Wire a real bus RPC peer for assistant.payload_metrics.
	hubIn, assistantOut := io.Pipe()
	assistantIn, hubOut := io.Pipe()
	hp, ap := rpc.New("h", hubOut), rpc.New("a", assistantOut)
	mgrStarted := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	var mode atomic.Int32 // 0 = ok, 1 = old manager unknown method
	ap.OnRequest = func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method != assistantwire.MethodPayloadMetrics {
			return nil, &rpc.Error{Code: bus.CodeUnknownMethod, Message: "unknown method " + method}
		}
		if mode.Load() == 1 {
			return nil, &rpc.Error{Code: bus.CodeUnknownMethod, Message: "unknown method " + method}
		}
		return assistantwire.PayloadMetricsSnapshot{
			Enabled:       true,
			StartedAt:     mgrStarted,
			UptimeSeconds: 42,
			ViewMemo:      assistantwire.ViewMemoStats{Requests: 7, OversizedSkips: 1},
		}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	go hp.Serve(ctx, hubIn)
	go ap.Serve(ctx, assistantIn)
	t.Cleanup(func() {
		cancel()
		hp.Close(io.EOF)
		ap.Close(io.EOF)
		_ = hubIn.Close()
		_ = assistantIn.Close()
		_ = hubOut.Close()
		_ = assistantOut.Close()
	})
	h.bus.current = map[string]*busConn{assistantwire.AssistantID: {peer: hp}}
	routes := h.routes()

	// 1. Loopback unauthenticated request returns 200 with combined Hub + Manager snapshots.
	reqLocal := httptest.NewRequest(http.MethodGet, "/api/v1/health/payload-metrics", nil)
	reqLocal.RemoteAddr = "127.0.0.1:42345"
	recLocal := httptest.NewRecorder()
	routes.ServeHTTP(recLocal, reqLocal)
	if recLocal.Code != http.StatusOK {
		t.Fatalf("loopback status = %d body = %s", recLocal.Code, recLocal.Body.String())
	}
	if recLocal.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", recLocal.Header().Get("Cache-Control"))
	}
	var resp assistantwire.HealthPayloadMetricsResponse
	if err := json.Unmarshal(recLocal.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.StartedAt.IsZero() || resp.Assistant == nil || !resp.AssistantStartedAt.Equal(mgrStarted) || resp.AssistantUptimeS != 42 {
		t.Fatalf("unexpected combined payload: %+v", resp)
	}
	if resp.AssistantErr != "" || resp.Assistant.ViewMemo.OversizedSkips != 1 {
		t.Fatalf("unexpected assistant section: %+v err=%q", resp.Assistant, resp.AssistantErr)
	}
	if len(resp.Hub.SessionItemsHTTP) != 1 || resp.Hub.SessionItemsHTTP[0].Thresholds.Over256KiB != 1 {
		t.Fatalf("unexpected hub section: %+v", resp.Hub)
	}

	// 2. Public caller is rejected with 403 Forbidden (exact same guard as /api/v1/health/deep).
	reqPub := httptest.NewRequest(http.MethodGet, "/api/v1/health/payload-metrics", nil)
	reqPub.RemoteAddr = "203.0.113.10:55555"
	recPub := httptest.NewRecorder()
	routes.ServeHTTP(recPub, reqPub)
	if recPub.Code != http.StatusForbidden {
		t.Fatalf("public status = %d, want 403 (body=%s)", recPub.Code, recPub.Body.String())
	}

	// 3. Old manager returning unknown method degrades gracefully with 200, assistant:null, assistant_error:"unsupported".
	mode.Store(1)
	reqOld := httptest.NewRequest(http.MethodGet, "/api/v1/health/payload-metrics", nil)
	reqOld.RemoteAddr = "127.0.0.1:42346"
	recOld := httptest.NewRecorder()
	routes.ServeHTTP(recOld, reqOld)
	if recOld.Code != http.StatusOK {
		t.Fatalf("old-manager status = %d, want 200", recOld.Code)
	}
	if !bytes.Contains(recOld.Body.Bytes(), []byte(`"assistant":null`)) {
		t.Fatalf("expected explicit \"assistant\":null, got %s", recOld.Body.String())
	}
	var oldResp assistantwire.HealthPayloadMetricsResponse
	if err := json.Unmarshal(recOld.Body.Bytes(), &oldResp); err != nil {
		t.Fatal(err)
	}
	if oldResp.Assistant != nil || oldResp.AssistantErr != "unsupported" {
		t.Fatalf("old-manager degraded payload = %+v, want assistant=nil assistant_error=unsupported", oldResp)
	}

	// 4. Disconnected manager degrades with 200 and assistant_error:"disconnected".
	h.bus.current = map[string]*busConn{}
	reqDisc := httptest.NewRequest(http.MethodGet, "/api/v1/health/payload-metrics", nil)
	reqDisc.RemoteAddr = "127.0.0.1:42347"
	recDisc := httptest.NewRecorder()
	routes.ServeHTTP(recDisc, reqDisc)
	if recDisc.Code != http.StatusOK {
		t.Fatalf("disconnected status = %d, want 200", recDisc.Code)
	}
	var discResp assistantwire.HealthPayloadMetricsResponse
	if err := json.Unmarshal(recDisc.Body.Bytes(), &discResp); err != nil {
		t.Fatal(err)
	}
	if discResp.Assistant != nil || discResp.AssistantErr != "disconnected" {
		t.Fatalf("disconnected payload = %+v", discResp)
	}
}

func TestRelayHTTPStripsSpoofedTrafficPlatformAndInjectsAuthoritative(t *testing.T) {
	h := newTestHub(t)
	const phoneToken = "phone-platform-token-1"
	h.store = &tokenStore{memStore: *newMemStore(), rows: map[string]db.DeviceToken{
		hashToken(phoneToken): {ID: "dev_phone_1", Name: "Phone", Kind: "phone", Role: roleFull},
	}, rev: map[string]bool{}}

	hubIn, assistantOut := io.Pipe()
	assistantIn, hubOut := io.Pipe()
	hp, ap := rpc.New("h", hubOut), rpc.New("a", assistantOut)
	got := make(chan assistantwire.HTTPRequest, 4)
	ap.OnRequest = func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method != assistantwire.MethodHTTP {
			return nil, errors.New("unexpected " + method)
		}
		var req assistantwire.HTTPRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		got <- req
		return assistantwire.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"items":[]}`)}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	go hp.Serve(ctx, hubIn)
	go ap.Serve(ctx, assistantIn)
	t.Cleanup(func() {
		cancel()
		hp.Close(io.EOF)
		ap.Close(io.EOF)
		_ = hubIn.Close()
		_ = assistantIn.Close()
		_ = hubOut.Close()
		_ = assistantOut.Close()
	})
	h.bus.current = map[string]*busConn{busAssistant: {peer: hp}}
	routes := h.routes()

	cases := []struct {
		name         string
		clientHeader string
		userAgent    string
		spoof        string
		wantPlatform string
	}{
		{
			name:         "browser UA strips spoofed ios header",
			userAgent:    "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)",
			spoof:        "ios",
			wantPlatform: "web",
		},
		{
			name:         "ios client header overrides spoofed web header",
			clientHeader: "ios-app/3.0+400",
			spoof:        "web",
			wantPlatform: "ios",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/v1/assistant/conversations/c1/feed", nil)
			r.RemoteAddr = "127.0.0.1:12345"
			r.Header.Set("Authorization", "Bearer "+phoneToken)
			r.Header.Set("X-Persona-Client-Protocol", "2")
			r.Header.Set("X-Persona-Min-Hub-Protocol", "1")
			if tc.clientHeader != "" {
				r.Header.Set(assistantwire.ClientHeader, tc.clientHeader)
			}
			if tc.userAgent != "" {
				r.Header.Set("User-Agent", tc.userAgent)
			}
			r.Header.Set(assistantwire.TrafficPlatformHeader, tc.spoof)
			r.Header["x-persona-traffic-platform"] = []string{"watchos"}
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			req := <-got
			vals := http.Header(req.Header).Values(assistantwire.TrafficPlatformHeader)
			if len(vals) != 1 || vals[0] != tc.wantPlatform {
				t.Fatalf("relayed %s = %v, want [%s]", assistantwire.TrafficPlatformHeader, vals, tc.wantPlatform)
			}
		})
	}
}

func TestHubPayloadMetricsSessionItemsUncompressedUnderGzip(t *testing.T) {
	t.Setenv(payloadmetrics.EnvVar, "1")
	h := newTestHub(t)
	bigText := strings.Repeat("compressible-payload-segment-", 300) // ~8.7 KiB uncompressed, tiny gzipped
	m := wireNode(t, func(raw json.RawMessage) any {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		if p["user_inputs"] == true {
			return proto.UserInputIndex{
				Total: 1,
				Inputs: []proto.UserInputPosition{
					{ID: "u1", Seq: 1, Preview: "hello"},
				},
			}
		}
		return map[string]any{
			"history":  "h1",
			"has_more": false,
			"items": []proto.Item{
				{ID: "u1#0", Seq: 1, Role: "user", Kind: proto.KindText, Text: "hi"},
				{ID: "a1#0", Seq: 2, Role: "assistant", Kind: proto.KindText, Text: bigText},
			},
		}
	})
	h.byID["m1"] = m
	h.machines = []*Machine{m}
	routes := h.routes()

	// Send turns=2 with Accept-Encoding: gzip so outer gzipResponses compresses on the wire,
	// while sessionItems countWriter measures exact pre-gzip uncompressed JSON bytes.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/m1/s1/items?turns=2", nil)
	req.RemoteAddr = "127.0.0.1:22222"
	req.Header.Set("Authorization", "Bearer "+h.cfg.Token)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("X-Persona-Client-Protocol", "2")
	req.Header.Set("X-Persona-Min-Hub-Protocol", "1")
	req.Header.Set(assistantwire.ClientHeader, "ios-app/3.0+400")
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip wire encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	uncompressed, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := int64(len(bytes.TrimSuffix(uncompressed, []byte("\n"))))

	// Also hit user_inputs, before_seq, after_seq, fold_expand, turns_other, default_latest.
	for _, query := range []string{"user_inputs=1", "before_seq=5", "after_seq=1", "from_seq=1&through_seq=2", "turns=5", ""} {
		u := "/api/v1/sessions/m1/s1/items"
		if query != "" {
			u += "?" + query
		}
		r := httptest.NewRequest(http.MethodGet, u, nil)
		r.RemoteAddr = "127.0.0.1:22223"
		r.Header.Set("Authorization", "Bearer "+h.cfg.Token)
		r.Header.Set("X-Persona-Client-Protocol", "2")
		r.Header.Set("X-Persona-Min-Hub-Protocol", "1")
		r.Header.Set(assistantwire.ClientHeader, "ios-app/3.0+400")
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("query %q status=%d body=%s", query, w.Code, w.Body.String())
		}
	}

	snap := h.ensurePayloadMetrics().Snapshot()
	modes := map[string]assistantwire.PayloadBytesSeries{}
	for _, s := range snap.SessionItemsHTTP {
		if s.Platform == "ios" {
			modes[s.Mode] = s
		}
	}
	t2, ok := modes["turns_2"]
	if !ok {
		t.Fatalf("missing turns_2 series: %+v", snap.SessionItemsHTTP)
	}
	if t2.SumBytes != wantBytes {
		t.Fatalf("turns_2 SumBytes = %d, want uncompressed %d (gzipped was %d)", t2.SumBytes, wantBytes, rec.Body.Len())
	}
	if t2.SumBytes <= int64(rec.Body.Len()) {
		t.Fatalf("expected uncompressed bytes (%d) > gzipped bytes (%d)", t2.SumBytes, rec.Body.Len())
	}
	for _, wantMode := range []string{"turns_2", "turns_other", "after_seq", "before_seq", "fold_expand", "user_inputs", "default_latest"} {
		if _, exists := modes[wantMode]; !exists {
			t.Fatalf("missing read_mode %q in %+v", wantMode, snap.SessionItemsHTTP)
		}
	}
}

func TestHubPayloadMetricsBacklogBroadcastAndOversizedFrames(t *testing.T) {
	t.Setenv(payloadmetrics.EnvVar, "1")
	h := newTestHub(t)

	// 1. sendBacklog initial_turns2 (1 page) + catchup_since hitting 8-page cap + slow-client drop.
	var pageNum atomic.Int32
	m := wireNode(t, func(raw json.RawMessage) any {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		if _, hasAfter := p["after_seq"]; hasAfter {
			n := int(pageNum.Add(1))
			return map[string]any{
				"history":    "h1",
				"more_after": true,
				"items": []proto.Item{
					{ID: fmt.Sprintf("i%d#0", n), Seq: n * 10, Role: "assistant", Kind: proto.KindText, Text: strings.Repeat("a", 200)},
				},
			}
		}
		return map[string]any{
			"history":  "h1",
			"has_more": true,
			"items": []proto.Item{
				{ID: "u1#0", Seq: 1, Role: "user", Kind: proto.KindText, Text: "q"},
				{ID: "a1#0", Seq: 2, Role: "assistant", Kind: proto.KindText, Text: strings.Repeat("b", 400)},
			},
		}
	})

	cInit := &client{hub: h, out: make(chan []byte, 32), traffic: trafficAttribution{platform: "ios"}}
	h.sendBacklog(context.Background(), cInit, m, "s1", 0)

	cCap := &client{hub: h, out: make(chan []byte, 32), traffic: trafficAttribution{platform: "ios"}}
	h.sendBacklog(context.Background(), cCap, m, "s1", 1)

	// Slow client with full channel triggers queue_dropped with zero phantom admitted bytes/frames/pages.
	cSlow := &client{hub: h, out: make(chan []byte, 1), traffic: trafficAttribution{platform: "web"}}
	cSlow.out <- []byte(`{"type":"noop"}`)
	h.sendBacklog(context.Background(), cSlow, m, "s1", 0)

	// Multi-page backlog tombstoned on page 2 must still preserve page 1 metrics.
	var tombPage atomic.Int32
	var mTomb *Machine
	mTomb = wireNode(t, func(raw json.RawMessage) any {
		n := int(tombPage.Add(1))
		if n == 2 && mTomb != nil {
			// Mark conversation deleted while page 2 is in flight.
			row := proto.Session{SessionID: "s-tomb"}
			row.SetDeleted(true)
			mTomb.mu.Lock()
			mTomb.sessions = []proto.Session{row}
			mTomb.mu.Unlock()
		}
		return map[string]any{
			"history":    "h-tomb",
			"more_after": true,
			"items": []proto.Item{
				{ID: fmt.Sprintf("t%d#0", n), Seq: n * 10, Role: "assistant", Kind: proto.KindText, Text: "page"},
			},
		}
	})
	mTomb.cfg.ID = "m-tomb"
	cTomb := &client{hub: h, out: make(chan []byte, 8), traffic: trafficAttribution{platform: "visionos"}}
	h.sendBacklog(context.Background(), cTomb, mTomb, "s-tomb", 1)

	// 2. itemsToSubscribers realtime broadcast (normal + rewrite downgrade + full drop + partial multi-frame drop).
	sub := &client{
		hub:         h,
		out:         make(chan []byte, 16),
		traffic:     trafficAttribution{platform: "ios"},
		subs:        map[[2]string]bool{{"m1", "s1"}: true},
		indexedSubs: map[[2]string]uint64{{"m1", "s1"}: 1},
	}
	sub.canonicalContracts.Store(true)
	subFull := &client{
		hub:         h,
		out:         make(chan []byte, 1),
		traffic:     trafficAttribution{platform: "android"},
		subs:        map[[2]string]bool{{"m1", "s1"}: true},
		indexedSubs: map[[2]string]uint64{{"m1", "s1"}: 1},
	}
	subFull.canonicalContracts.Store(true)
	subFull.out <- []byte(`{"type":"full"}`)
	subPartial := &client{
		hub:         h,
		out:         make(chan []byte, 1),
		traffic:     trafficAttribution{platform: "macos"},
		subs:        map[[2]string]bool{{"m1", "s-split"}: true},
		indexedSubs: map[[2]string]uint64{{"m1", "s-split"}: 1},
	}
	subPartial.canonicalContracts.Store(true)
	h.mu.Lock()
	h.clients[sub] = struct{}{}
	h.clients[subFull] = struct{}{}
	h.clients[subPartial] = struct{}{}
	_ = h.audienceLocked()
	h.mu.Unlock()

	from0, to1 := 0, 1
	h.itemsToSubscribers("m1", "s1", []proto.Item{{ID: "x1#0", Seq: 1, Role: "assistant", Kind: proto.KindText, Text: "live"}}, itemSpan{History: "h1", FromSeq: &from0, ToSeq: &to1}, false)

	// Trigger rewrite downgrade (> wsRewriteBroadcastMaxBytes = 2 MiB with from_seq=0 and history).
	// The downgrade sends an empty reset frame (0 items), so SumItems must NOT include the 5 dropped items.
	bigChunk := strings.Repeat("R", 600<<10)
	oversizedItems := make([]proto.Item, 5)
	for i := range oversizedItems {
		oversizedItems[i] = proto.Item{ID: fmt.Sprintf("r%d#0", i+1), Seq: i + 1, Role: "assistant", Kind: proto.KindText, Text: bigChunk}
	}
	to5 := 5
	h.itemsToSubscribers("m1", "s1", oversizedItems, itemSpan{History: "h-rewrite", FromSeq: &from0, ToSeq: &to5}, true)

	// Trigger 2-frame split (from_seq=1 so not a rewrite downgrade) into channel capacity 1 -> exactly 1 frame/1 item admitted, 1 dropped.
	from1, to2 := 1, 2
	splitChunk := strings.Repeat("S", 300<<10)
	h.itemsToSubscribers("m1", "s-split", []proto.Item{
		{ID: "sp1#0", Seq: 1, Role: "assistant", Kind: proto.KindText, Text: splitChunk},
		{ID: "sp2#0", Seq: 2, Role: "assistant", Kind: proto.KindText, Text: splitChunk},
	}, itemSpan{History: "h-split", FromSeq: &from1, ToSeq: &to2}, false)

	// 3. warnOversizedFrameAt (>= threshold recorded even with logger==nil; < threshold ignored; unknown type -> "other").
	cFrame := &client{hub: h, traffic: trafficAttribution{platform: "ios"}}
	frameItems, _ := json.Marshal(map[string]any{"type": "items", "machine_id": "m1", "session_id": "secret-sid", "payload": strings.Repeat("X", 2048)})
	cFrame.warnOversizedFrameAt(frameItems, 1024)
	cFrame.warnOversizedFrameAt(frameItems, len(frameItems)+1) // below threshold -> ignored
	frameWeird, _ := json.Marshal(map[string]any{"type": "custom_secret_conv", "payload": strings.Repeat("Y", 2048)})
	cFrame.warnOversizedFrameAt(frameWeird, 1024)

	snap := h.ensurePayloadMetrics().Snapshot()

	// Verify backlog series.
	backlogs := map[string]assistantwire.PayloadBacklogSeries{}
	for _, b := range snap.WSBacklog {
		backlogs[b.Platform+"/"+b.Mode] = b
	}
	if b := backlogs["ios/initial_turns2"]; b.Count != 1 || b.SumPages != 1 || b.HitPageCap != 0 || b.TotalBytes.SumBytes == 0 || b.TotalBytes.SumItems != 2 {
		t.Fatalf("ios/initial_turns2 = %+v", b)
	}
	if b := backlogs["ios/catchup_since"]; b.Count != 1 || b.SumPages != backlogPages || b.HitPageCap != 1 || b.HitPageCapPct != 100 {
		t.Fatalf("ios/catchup_since = %+v", b)
	}
	if b := backlogs["web/initial_turns2"]; b.Count != 1 || b.QueueDropped != 1 || b.TotalBytes.SumBytes != 0 || b.SumFrames != 0 || b.SumPages != 0 || b.TotalBytes.SumItems != 0 {
		t.Fatalf("web/initial_turns2 = %+v, want queue_dropped=1 with zero admitted bytes/frames/pages/items", b)
	}
	if b := backlogs["visionos/catchup_since"]; b.Count != 1 || b.SumPages != 1 || b.SumFrames != 1 || b.TotalBytes.SumItems != 1 || b.TotalBytes.SumBytes == 0 {
		t.Fatalf("visionos/catchup_since (tombstoned on page 2) = %+v, want page 1 preserved", b)
	}

	// Verify broadcast series.
	bcasts := map[string]assistantwire.PayloadBroadcastSeries{}
	for _, b := range snap.WSBroadcast {
		bcasts[b.Platform] = b
	}
	if b := bcasts["ios"]; b.Deliveries.Count != 2 || b.RewriteDowngrades != 1 || b.Deliveries.SumItems != 1 || b.SumFrames != 2 {
		t.Fatalf("ios ws_broadcast = %+v, want count=2 rewrite_downgrades=1 sum_items=1 sum_frames=2", b)
	}
	if b := bcasts["android"]; b.Deliveries.Count != 2 || b.QueueDropped != 2 || b.Deliveries.SumBytes != 0 || b.SumFrames != 0 || b.Deliveries.SumItems != 0 {
		t.Fatalf("android full-queue ws_broadcast = %+v, want count=2 dropped=2 zero admitted bytes/frames/items", b)
	}
	if b := bcasts["macos"]; b.Deliveries.Count != 1 || b.QueueDropped != 1 || b.SumFrames != 1 || b.Deliveries.SumItems != 1 || b.Deliveries.SumBytes == 0 {
		t.Fatalf("macos partial multi-frame drop ws_broadcast = %+v, want 1 admitted frame/item and dropped=1", b)
	}

	// Verify oversized frames series & zero privacy leak.
	oversized := map[string]assistantwire.PayloadBytesSeries{}
	for _, f := range snap.WSOversizedFrames {
		oversized[f.Platform+"/"+f.FrameLabel] = f
	}
	if f := oversized["ios/items"]; f.Count != 1 || f.SumBytes != int64(len(frameItems)) {
		t.Fatalf("ios/items oversized = %+v", f)
	}
	if f := oversized["ios/other"]; f.Count != 1 || f.SumBytes != int64(len(frameWeird)) {
		t.Fatalf("ios/other oversized = %+v", f)
	}
	raw, _ := json.Marshal(snap)
	for _, secret := range []string{"secret-sid", "custom_secret_conv"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("hub snapshot leaked %q: %s", secret, raw)
		}
	}
}

func TestHubPayloadMetricsSendBacklogMatchesProjectedWireBytes(t *testing.T) {
	t.Setenv(payloadmetrics.EnvVar, "1")
	h := newTestHub(t)

	m := wireNode(t, func(raw json.RawMessage) any {
		return map[string]any{
			"history":  "h-proj",
			"has_more": false,
			"items": []proto.Item{
				{ID: "t1#0", Seq: 1, Role: "assistant", Kind: proto.KindToolUse, ToolName: "persona_settings"},
			},
		}
	})

	cCanon := &client{hub: h, out: make(chan []byte, 4), traffic: trafficAttribution{platform: "ios"}}
	cCanon.canonicalContracts.Store(true)
	h.sendBacklog(context.Background(), cCanon, m, "s-proj", 0)
	canonFrame := <-cCanon.out

	cLegacy := &client{hub: h, out: make(chan []byte, 4), traffic: trafficAttribution{platform: "web"}}
	h.sendBacklog(context.Background(), cLegacy, m, "s-proj", 0)
	legacyFrame := <-cLegacy.out

	if len(canonFrame) == len(legacyFrame) {
		t.Fatalf("expected legacy compat projection to alter frame length: canon=%d legacy=%d", len(canonFrame), len(legacyFrame))
	}

	snap := h.ensurePayloadMetrics().Snapshot()
	byPlat := map[string]assistantwire.PayloadBacklogSeries{}
	for _, b := range snap.WSBacklog {
		byPlat[b.Platform] = b
	}
	if b := byPlat["ios"]; b.TotalBytes.SumBytes != int64(len(canonFrame)) || b.MaxFrameBytes != int64(len(canonFrame)) {
		t.Fatalf("canonical backlog bytes=%d max=%d, want exact dequeued len %d", b.TotalBytes.SumBytes, b.MaxFrameBytes, len(canonFrame))
	}
	if b := byPlat["web"]; b.TotalBytes.SumBytes != int64(len(legacyFrame)) || b.MaxFrameBytes != int64(len(legacyFrame)) {
		t.Fatalf("legacy backlog bytes=%d max=%d, want exact projected dequeued len %d", b.TotalBytes.SumBytes, b.MaxFrameBytes, len(legacyFrame))
	}
}
