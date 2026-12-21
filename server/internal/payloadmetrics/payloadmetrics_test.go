package payloadmetrics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestByteHistogramExactBoundariesAndThresholds(t *testing.T) {
	c := NewHubCollectorWithOptions(true, MaxBucketsPerTable)

	// Hit every finite upper bound (<= bound) plus one value in the +Inf bucket (>16 MiB).
	for i, bound := range ByteBounds {
		c.RecordSessionItemsHTTP("ios-app/3.0+400", "turns_2", bound, i+1)
	}
	const infVal = (16 << 20) + 1
	c.RecordSessionItemsHTTP("ios", "turns_2", infVal, 99)

	snap := c.Snapshot()
	if len(snap.SessionItemsHTTP) != 1 {
		t.Fatalf("got %d series, want 1", len(snap.SessionItemsHTTP))
	}
	s := snap.SessionItemsHTTP[0]
	if s.Platform != "ios" || s.Mode != "turns_2" {
		t.Fatalf("unexpected key: %+v", s)
	}
	if s.Count != 18 {
		t.Fatalf("count = %d, want 18", s.Count)
	}
	if len(s.Buckets) != 18 {
		t.Fatalf("len(buckets) = %d, want 18", len(s.Buckets))
	}
	for i, b := range s.Buckets {
		if b.Count != 1 {
			t.Fatalf("bucket[%d] (%+v) count = %d, want 1", i, b, b.Count)
		}
		if i < len(ByteBounds) {
			if b.Inf || b.LE != ByteBounds[i] {
				t.Fatalf("bucket[%d] = %+v, want LE=%d Inf=false", i, b, ByteBounds[i])
			}
		} else if !b.Inf || b.LE != 0 {
			t.Fatalf("last bucket = %+v, want Inf=true LE=0", b)
		}
	}
	// Bounds strictly above each threshold:
	// >64K: 128K,256K,384K,512K,768K,1M,1.5M,2M,3M,4M,8M,16M,+Inf => 13
	// >256K: 384K,512K,768K,1M,1.5M,2M,3M,4M,8M,16M,+Inf => 11
	// >512K: 768K,1M,1.5M,2M,3M,4M,8M,16M,+Inf => 9
	// >1M: 1.5M,2M,3M,4M,8M,16M,+Inf => 7
	// >2M: 3M,4M,8M,16M,+Inf => 5
	if s.Thresholds.Over64KiB != 13 ||
		s.Thresholds.Over256KiB != 11 ||
		s.Thresholds.Over512KiB != 9 ||
		s.Thresholds.Over1MiB != 7 ||
		s.Thresholds.Over2MiB != 5 {
		t.Fatalf("thresholds = %+v", s.Thresholds)
	}
	if s.MaxBytes != infVal || s.MaxItems != 99 {
		t.Fatalf("maxBytes=%d maxItems=%d, want %d and 99", s.MaxBytes, s.MaxItems, infVal)
	}
	if !(0 <= s.P50Bytes && s.P50Bytes <= s.P95Bytes && s.P95Bytes <= s.P99Bytes && s.P99Bytes <= s.MaxBytes) {
		t.Fatalf("non-monotonic percentiles: p50=%d p95=%d p99=%d max=%d", s.P50Bytes, s.P95Bytes, s.P99Bytes, s.MaxBytes)
	}
}

func TestByteHistogramPercentilesClampedToMax(t *testing.T) {
	c := NewHubCollectorWithOptions(true, MaxBucketsPerTable)
	for range 100 {
		c.RecordSessionItemsHTTP("web", "default_latest", 500, 1)
	}
	s := c.Snapshot().SessionItemsHTTP[0]
	if s.MaxBytes != 500 {
		t.Fatalf("maxBytes = %d, want 500", s.MaxBytes)
	}
	if s.P50Bytes > 500 || s.P95Bytes > 500 || s.P99Bytes > 500 {
		t.Fatalf("percentiles exceeded maxBytes=500: p50=%d p95=%d p99=%d", s.P50Bytes, s.P95Bytes, s.P99Bytes)
	}
	// 95 samples in <=64K, 5 samples in 512K..768K => P95 must sit near 64K, P99 in (512K, 768K].
	c2 := NewHubCollectorWithOptions(true, MaxBucketsPerTable)
	for range 95 {
		c2.RecordSessionItemsHTTP("ios", "turns_2", 60<<10, 2)
	}
	for range 5 {
		c2.RecordSessionItemsHTTP("ios", "turns_2", 700<<10, 10)
	}
	s2 := c2.Snapshot().SessionItemsHTTP[0]
	if s2.P95Bytes != 64<<10 {
		t.Fatalf("P95Bytes = %d, want %d", s2.P95Bytes, 64<<10)
	}
	if s2.P99Bytes <= 512<<10 || s2.P99Bytes > 700<<10 {
		t.Fatalf("P99Bytes = %d, want in (512KiB, 700KiB]", s2.P99Bytes)
	}
}

func TestAllZeroSampleQuantilesDoNotExceedMax(t *testing.T) {
	mc := NewManagerCollectorWithOptions(true, MaxBucketsPerTable)
	for range 10 {
		mc.RecordFeed(
			"ios", "since", "ordinary", true,
			NewFeedEncodedSizes(128, 2, 2, 4, 0, 0, 0),
			0, 0, 0, 0, 0,
			0, 0, 0,
		)
	}
	ms := mc.Snapshot()
	if len(ms.TaskCards) != 1 || len(ms.TaskCardsDuration) != 1 {
		t.Fatalf("expected 1 series each, got cards=%d dur=%d", len(ms.TaskCards), len(ms.TaskCardsDuration))
	}
	tc := ms.TaskCards[0]
	if tc.MaxBytes != 0 || tc.P50Bytes != 0 || tc.P95Bytes != 0 || tc.P99Bytes != 0 {
		t.Fatalf("all-zero task_cards produced non-zero quantiles: %+v", tc)
	}
	td := ms.TaskCardsDuration[0]
	if td.MaxUS != 0 || td.P50US != 0 || td.P95US != 0 || td.P99US != 0 {
		t.Fatalf("all-zero duration produced non-zero quantiles: %+v", td)
	}
}

func TestRatioAndDurationHistograms(t *testing.T) {
	c := NewManagerCollectorWithOptions(true, MaxBucketsPerTable)

	// Hit all 10 ratio buckets: 0%, 5%, 10%, 20%, 30%, 50%, 70%, 85%, 95%, 100%.
	cases := []struct {
		cards, total int64
		count        int
		dur          time.Duration
	}{
		{0, 1000, 0, 50 * time.Microsecond},     // 0%
		{50, 1000, 1, 500 * time.Microsecond},   // 5%
		{100, 1000, 1, 1 * time.Millisecond},    // 10%
		{200, 1000, 2, 10 * time.Millisecond},   // 20%
		{300, 1000, 3, 25 * time.Millisecond},   // 30% (>=25%)
		{500, 1000, 4, 50 * time.Millisecond},   // 50% (>=25%, >=50ms)
		{700, 1000, 5, 100 * time.Millisecond},  // 70% (>=25%, >=50ms)
		{850, 1000, 6, 250 * time.Millisecond},  // 85% (>=25%, >=50ms)
		{950, 1000, 7, 500 * time.Millisecond},  // 95% (>=25%, >=50ms)
		{1000, 1000, 8, 1200 * time.Millisecond}, // 100% (>=25%, >=50ms)
	}
	for _, tc := range cases {
		c.RecordFeed(
			"ios", "paginated_first", "direction_lead", false,
			NewFeedEncodedSizes(tc.total, 0, 0, tc.cards, 0, 0, 0),
			0, 0, 0, tc.count, tc.dur,
			0, 0, 0,
		)
	}

	snap := c.Snapshot()
	if len(snap.TaskCardsRatio) != 1 || len(snap.TaskCardsDuration) != 1 {
		t.Fatalf("unexpected series lens: ratio=%d dur=%d", len(snap.TaskCardsRatio), len(snap.TaskCardsDuration))
	}
	r := snap.TaskCardsRatio[0]
	if r.Count != 10 || len(r.Buckets) != 10 {
		t.Fatalf("ratio count=%d buckets=%d", r.Count, len(r.Buckets))
	}
	for i, b := range r.Buckets {
		if b.Count != 1 || b.LE != RatioBounds[i] {
			t.Fatalf("ratio bucket[%d] = %+v, want LE=%d Count=1", i, b, RatioBounds[i])
		}
	}
	// Sum cards = 4650, sum total = 10000 => weighted = 46.50%
	if r.SumNumeratorBytes != 4650 || r.SumDenominatorBytes != 10000 || r.WeightedRatioPct != 46.5 {
		t.Fatalf("weighted ratio = %+v, want 4650/10000 = 46.5%%", r)
	}
	if r.Over25PctCount != 6 {
		t.Fatalf("Over25PctCount = %d, want 6", r.Over25PctCount)
	}
	if r.P50Pct > r.P95Pct || r.P95Pct > r.P99Pct {
		t.Fatalf("non-monotonic ratio percentiles: %+v", r)
	}

	d := snap.TaskCardsDuration[0]
	if d.Count != 10 || d.Over50MSCount != 5 {
		t.Fatalf("duration = %+v, want count=10 over50ms=5", d)
	}
	if d.MaxUS != 1_200_000 {
		t.Fatalf("maxUS = %d, want 1200000", d.MaxUS)
	}
}

func TestSkipSnapshotIsolatedFromViewsDistribution(t *testing.T) {
	c := NewManagerCollectorWithOptions(true, MaxBucketsPerTable)
	c.RecordFeed(
		"ios", "paginated_first", "main", false,
		NewFeedEncodedSizes(10000, 1200, 0, 0, 4000, 500, 100),
		5, 2, 0, 0, 0,
		2, 1, 1,
	)
	c.RecordFeed(
		"ios", "paginated_next_nosnap", "main", true,
		NewFeedEncodedSizes(2000, 0, 0, 0, 0, 0, 0),
		0, 0, 0, 0, 0,
		0, 0, 0,
	)

	snap := c.Snapshot()
	if len(snap.ViewsSnapshot) != 1 || snap.ViewsSnapshot[0].Count != 1 || snap.ViewsSnapshot[0].SumBytes != 4600 {
		t.Fatalf("views_snapshot = %+v, want 1 sample of 4600 bytes", snap.ViewsSnapshot)
	}
	if len(snap.FeedSkipSnapshot) != 1 || snap.FeedSkipSnapshot[0].Count != 1 || snap.FeedSkipSnapshot[0].Mode != "paginated_next_nosnap" {
		t.Fatalf("feed_skip_snapshot = %+v", snap.FeedSkipSnapshot)
	}
	if len(snap.FeedTotal) != 2 {
		t.Fatalf("feed_total should track both modes, got %d", len(snap.FeedTotal))
	}
	// Verify totalItemsCount vs itemsFieldCount separation (e.g. tail reads with pending_items).
	for _, s := range snap.FeedTotal {
		if s.Mode == "paginated_first" && s.SumItems != 5 {
			t.Fatalf("feed_total SumItems = %d, want 5", s.SumItems)
		}
	}
	for _, s := range snap.FeedItems {
		if s.Mode == "paginated_first" && s.SumItems != 2 {
			t.Fatalf("feed_items SumItems = %d, want 2", s.SumItems)
		}
	}
}

func TestViewMemoGaugeIgnoresOutOfOrderSeq(t *testing.T) {
	c := NewManagerCollectorWithOptions(true, MaxBucketsPerTable)
	// Newer seq=2 arrives before older seq=1 (two concurrent ConversationViews leaving viewMemo.mu out of order).
	c.RecordViewMemo(2, 1, 2, 1000, false, 1, 2048, 2, 4<<20)
	c.RecordViewMemo(1, 0, 3, 5000, false, 0, 8192, 5, 4<<20)
	// Zero seq must NOT bypass monotonicity once a sequenced sample has been recorded.
	c.RecordViewMemo(0, 0, 1, 100, false, 0, 9999, 9, 4<<20)

	vm := c.Snapshot().ViewMemo
	if vm.Requests != 3 || vm.PartialHits != 1 || vm.Misses != 2 || vm.ReusedCards != 1 || vm.FetchedCards != 6 || vm.LRUEvictions != 1 {
		t.Fatalf("counters must accumulate regardless of order: %+v", vm)
	}
	if vm.PeakBytes != 9999 || vm.MaxConvSnapshotBytes != 5000 {
		t.Fatalf("peaks must still reflect all samples: %+v", vm)
	}
	if vm.CurrentBytes != 2048 || vm.CurrentConvs != 2 {
		t.Fatalf("live gauges regressed on stale/zero seq: currentBytes=%d currentConvs=%d, want 2048 and 2", vm.CurrentBytes, vm.CurrentConvs)
	}

	// Wrap-around across MaxUint64 -> 1 must continue advancing live gauges.
	cWrap := NewManagerCollectorWithOptions(true, MaxBucketsPerTable)
	cWrap.RecordViewMemo(math.MaxUint64, 1, 0, 500, false, 0, 1000, 1, 4<<20)
	cWrap.RecordViewMemo(1, 1, 0, 600, false, 0, 3000, 3, 4<<20)
	vmWrap := cWrap.Snapshot().ViewMemo
	if vmWrap.CurrentBytes != 3000 || vmWrap.CurrentConvs != 3 {
		t.Fatalf("wrap-around seq=1 failed to advance live gauges: %+v", vmWrap)
	}
}

func TestNumericSaturationPreventsWraparoundAndTruncation(t *testing.T) {
	mc := NewManagerCollectorWithOptions(true, MaxBucketsPerTable)
	mc.RecordFeed("ios", "since", "main", false, NewFeedEncodedSizes(math.MaxInt64, math.MaxInt64, 0, math.MaxInt64, math.MaxInt64, 1, 1), 1, 1, 0, 1, time.Duration(math.MaxInt64), 1, 1, 1)
	mc.RecordFeed("ios", "since", "main", false, NewFeedEncodedSizes(1, 1, 0, 1, 1, 1, 1), 1, 1, 0, 1, time.Microsecond, 1, 1, 1)
	ms := mc.Snapshot()
	if ms.FeedTotal[0].SumBytes != math.MaxInt64 || ms.TaskCardsRatio[0].SumNumeratorBytes != math.MaxInt64 || ms.ViewsSnapshot[0].SumBytes != math.MaxInt64 {
		t.Fatalf("expected int64 saturation at MaxInt64, got total=%d ratioNum=%d views=%d",
			ms.FeedTotal[0].SumBytes, ms.TaskCardsRatio[0].SumNumeratorBytes, ms.ViewsSnapshot[0].SumBytes)
	}

	hc := NewHubCollectorWithOptions(true, MaxBucketsPerTable)
	largeCount := int(int64(1) << 32)
	if int64(largeCount) == int64(1)<<32 { // 64-bit platform
		hc.RecordWSBacklog("ios", "catchup_since", math.MaxInt64, math.MaxInt64, largeCount, 1, largeCount, false, false)
		hc.RecordWSBacklog("ios", "catchup_since", 1, 1, 1, 1, 1, false, false)
		bs := hc.Snapshot().WSBacklog[0]
		if bs.TotalBytes.SumBytes != math.MaxInt64 {
			t.Fatalf("backlog SumBytes wrapped: %d", bs.TotalBytes.SumBytes)
		}
		if bs.MaxFrames != math.MaxUint32 || bs.MaxPages != math.MaxUint32 {
			t.Fatalf("uint32 clamp failed: maxFrames=%d maxPages=%d, want %d", bs.MaxFrames, bs.MaxPages, uint64(math.MaxUint32))
		}
	}
}

func TestResidentMemoryHardCapUnder32KiB(t *testing.T) {
	// Independent Go SwissTable + allocator size-class estimator (does NOT reuse production constants).
	roundAlloc := func(sz uintptr) int {
		n := int(sz)
		switch {
		case n <= 128:
			return ((n + 15) / 16) * 16
		case n <= 256:
			return ((n + 31) / 32) * 32
		case n <= 512:
			return ((n + 63) / 64) * 64
		default:
			return ((n + 127) / 128) * 128
		}
	}
	independentMapBytes := func(entries int) int {
		if entries <= 0 {
			return 0
		}
		keySz := reflect.TypeOf(dimKey{}).Size()
		ptrSz := reflect.TypeOf((*byteHist)(nil)).Size()
		slotSz := ((keySz + ptrSz + ptrSz - 1) / ptrSz) * ptrSz
		groupSz := roundAlloc(8 + 8*slotSz) // 8-byte ctrl word + 8 aligned (key, value) slots
		capSlots := 8
		for entries > (capSlots*7)/8 {
			capSlots *= 2
		}
		return 256 + (capSlots/8)*groupSz
	}

	// Verify compact 4-byte dimKey and allocator constants cover real reflected sizes.
	if got := reflect.TypeOf(dimKey{}).Size(); got != 4 {
		t.Fatalf("dimKey size = %d, want compact 4 bytes", got)
	}
	if got := roundAlloc(reflect.TypeOf(managerSlot{}).Size()); got > managerSlotAllocBytes {
		t.Fatalf("managerSlotAllocBytes=%d < reflected rounded size %d", managerSlotAllocBytes, got)
	}
	if got := roundAlloc(reflect.TypeOf(viewsGroup{}).Size()); got > viewsGroupAllocBytes {
		t.Fatalf("viewsGroupAllocBytes=%d < reflected rounded size %d", viewsGroupAllocBytes, got)
	}
	if got := roundAlloc(reflect.TypeOf(byteHist{}).Size()); got > byteHistAllocBytes {
		t.Fatalf("byteHistAllocBytes=%d < reflected rounded size %d", byteHistAllocBytes, got)
	}
	if got := roundAlloc(reflect.TypeOf(backlogAgg{}).Size()); got > backlogAggAllocBytes {
		t.Fatalf("backlogAggAllocBytes=%d < reflected rounded size %d", backlogAggAllocBytes, got)
	}
	if got := roundAlloc(reflect.TypeOf(broadcastAgg{}).Size()); got > broadcastAggAllocBytes {
		t.Fatalf("broadcastAggAllocBytes=%d < reflected rounded size %d", broadcastAggAllocBytes, got)
	}

	platforms := []string{"ios", "web", "macos", "watchos", "visionos", "android", "harmony", "unknown"}
	modes := []string{"since", "paginated_first", "paginated_next_full", "paginated_next_nosnap", "legacy_full", "bounded_default", "tail_first", "tail_older", "tail_pending"}
	convs := []string{"main", "direction_lead", "background", "ordinary"}

	// 1. Hammer ManagerCollector with all 288 valid allowlist combinations (skipSnapshot=true, then upgrading to false).
	mc := NewManagerCollectorWithOptions(true, 999)
	total := 0
	for _, skip := range []bool{true, false} {
		for _, p := range platforms {
			for _, m := range modes {
				for _, cv := range convs {
					mc.RecordFeed(
						p, m, cv, skip,
						NewFeedEncodedSizes(512, 128, 64, 64, 128, 32, 32),
						2, 2, 1, 1, time.Millisecond,
						1, 1, 1,
					)
					total++
				}
			}
		}
	}
	mc.mu.Lock()
	mcSlots := len(mc.slots)
	mcViews := 0
	for _, slot := range mc.slots {
		if slot.views != nil {
			mcViews++
		}
	}
	mc.mu.Unlock()
	mcMeasured := roundAlloc(reflect.TypeOf(ManagerCollector{}).Size()) +
		independentMapBytes(mcSlots) +
		mcSlots*roundAlloc(reflect.TypeOf(managerSlot{}).Size()) +
		mcViews*roundAlloc(reflect.TypeOf(viewsGroup{}).Size())
	if mcSlots > MaxBucketsPerTable {
		t.Fatalf("manager slots=%d exceeded MaxBucketsPerTable=%d", mcSlots, MaxBucketsPerTable)
	}
	if mcMeasured >= MaxResidentBytes {
		t.Fatalf("manager independently measured resident bytes=%d exceeded hard cap %d (slots=%d views=%d)", mcMeasured, MaxResidentBytes, mcSlots, mcViews)
	}
	ms := mc.Snapshot()
	if ms.TableOverflowCount == 0 {
		t.Fatalf("expected manager TableOverflowCount > 0")
	}
	var sumFeed, sumViews int64
	foundOverflow := false
	for _, s := range ms.FeedTotal {
		sumFeed += s.Count
		if s.Platform == "other" && s.Mode == "other" && s.ConvCategory == "other" {
			foundOverflow = true
		}
	}
	for _, s := range ms.ViewsSnapshot {
		sumViews += s.Count
	}
	if !foundOverflow {
		t.Fatalf("missing overflow 'other' bucket in manager snapshot")
	}
	if sumFeed != int64(total) || sumViews != int64(total/2) {
		t.Fatalf("samples lost under cap: feed=%d/%d views=%d/%d", sumFeed, total, sumViews, total/2)
	}

	// 2. Hammer HubCollector across all 4 tables AND alternating 2-table growth (including overflow rehash).
	readModes := []string{"turns_2", "turns_other", "after_seq", "before_seq", "fold_expand", "user_inputs", "default_latest", "window"}
	backlogModes := []string{"initial_turns2", "catchup_since"}
	frameLabels := []string{"items", "sessions", "sessions_delta", "task_plan", "feed_item", "assistant_view", "assistant_view_action", "assistant_view_block", "live_text", "interaction", "error"}
	measureHub := func(hc *HubCollector) int {
		hc.mu.Lock()
		defer hc.mu.Unlock()
		return roundAlloc(reflect.TypeOf(HubCollector{}).Size()) +
			independentMapBytes(len(hc.sessionItems)) + len(hc.sessionItems)*roundAlloc(reflect.TypeOf(byteHist{}).Size()) +
			independentMapBytes(len(hc.wsBacklog)) + len(hc.wsBacklog)*roundAlloc(reflect.TypeOf(backlogAgg{}).Size()) +
			independentMapBytes(len(hc.wsBroadcast)) + len(hc.wsBroadcast)*roundAlloc(reflect.TypeOf(broadcastAgg{}).Size()) +
			independentMapBytes(len(hc.oversizedFrames)) + len(hc.oversizedFrames)*roundAlloc(reflect.TypeOf(byteHist{}).Size())
	}

	hcAlt := NewHubCollectorWithOptions(true, 999)
	for i := range 64 {
		hcAlt.RecordSessionItemsHTTP(platforms[i%len(platforms)], readModes[i/len(platforms)], 1024, 1)
		hcAlt.RecordWSOversizedFrame(platforms[i%len(platforms)], frameLabels[i/len(platforms)], 600<<10)
	}
	if got := measureHub(hcAlt); got >= MaxResidentBytes {
		t.Fatalf("alternating 2-table hub measured bytes=%d exceeded hard cap %d", got, MaxResidentBytes)
	}

	hc := NewHubCollectorWithOptions(true, 999)
	var wantHTTP, wantBacklog, wantBroadcast, wantOversized int64
	for _, p := range platforms {
		for _, rm := range readModes {
			hc.RecordSessionItemsHTTP(p, rm, 1024, 2)
			wantHTTP++
		}
		for _, bm := range backlogModes {
			hc.RecordWSBacklog(p, bm, 1024, 1024, 1, 2, 1, false, false)
			wantBacklog++
		}
		hc.RecordWSBroadcast(p, 512, 512, 1, 1, false, false)
		wantBroadcast++
		for _, fl := range frameLabels {
			hc.RecordWSOversizedFrame(p, fl, 600<<10)
			wantOversized++
		}
	}
	if got := measureHub(hc); got >= MaxResidentBytes {
		t.Fatalf("all-4-table hub independently measured bytes=%d exceeded hard cap %d", got, MaxResidentBytes)
	}
	hs := hc.Snapshot()
	if len(hs.SessionItemsHTTP) > MaxBucketsPerTable || len(hs.WSBacklog) > MaxBucketsPerTable || len(hs.WSBroadcast) > MaxBucketsPerTable || len(hs.WSOversizedFrames) > MaxBucketsPerTable {
		t.Fatalf("hub table exceeded MaxBucketsPerTable=%d", MaxBucketsPerTable)
	}
	var gotHTTP, gotBacklog, gotBroadcast, gotOversized int64
	for _, s := range hs.SessionItemsHTTP {
		gotHTTP += s.Count
	}
	for _, s := range hs.WSBacklog {
		gotBacklog += s.Count
	}
	for _, s := range hs.WSBroadcast {
		gotBroadcast += s.Deliveries.Count
	}
	for _, s := range hs.WSOversizedFrames {
		gotOversized += s.Count
	}
	if gotHTTP != wantHTTP || gotBacklog != wantBacklog || gotBroadcast != wantBroadcast || gotOversized != wantOversized {
		t.Fatalf("hub samples lost: http=%d/%d backlog=%d/%d bcast=%d/%d oversized=%d/%d",
			gotHTTP, wantHTTP, gotBacklog, wantBacklog, gotBroadcast, wantBroadcast, gotOversized, wantOversized)
	}

	// 3. Explicit per-table cap (16) routes excess entries to "other".
	hcSmall := NewHubCollectorWithOptions(true, 16)
	for _, p := range platforms {
		for _, rm := range readModes {
			hcSmall.RecordSessionItemsHTTP(p, rm, 256, 1)
		}
	}
	smallSnap := hcSmall.Snapshot()
	if len(smallSnap.SessionItemsHTTP) != 16 || smallSnap.TableOverflowCount == 0 {
		t.Fatalf("explicit cap 16 failed: len=%d overflow=%d", len(smallSnap.SessionItemsHTTP), smallSnap.TableOverflowCount)
	}
}

func TestAllowlistStripsArbitraryStringsAndSecrets(t *testing.T) {
	c := NewHubCollectorWithOptions(true, MaxBucketsPerTable)
	c.RecordSessionItemsHTTP("conv_secret_123/evil-device-name", "secret_mode_xyz", 1024, 1)
	c.RecordWSOversizedFrame("Bearer sk-secret-token", "secret_frame_conv_abc", 600<<10)

	raw, err := json.Marshal(c.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"conv_secret", "evil-device", "secret_mode", "sk-secret", "secret_frame"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("snapshot leaked %q: %s", forbidden, raw)
		}
	}
	snap := c.Snapshot()
	if snap.SessionItemsHTTP[0].Platform != "unknown" || snap.SessionItemsHTTP[0].Mode != "other" {
		t.Fatalf("unexpected normalized sessionItems key: %+v", snap.SessionItemsHTTP[0])
	}
	if snap.WSOversizedFrames[0].Platform != "unknown" || snap.WSOversizedFrames[0].FrameLabel != "other" {
		t.Fatalf("unexpected normalized oversized key: %+v", snap.WSOversizedFrames[0])
	}
}

func TestEnvVarDisablesCollection(t *testing.T) {
	t.Setenv(EnvVar, "0")
	if EnabledFromEnv() {
		t.Fatal("EnabledFromEnv() = true when PERSONA_PAYLOAD_METRICS=0")
	}
	mc := NewManagerCollector()
	hc := NewHubCollector()
	if mc.Enabled() || hc.Enabled() {
		t.Fatal("collectors should be disabled when PERSONA_PAYLOAD_METRICS=0")
	}
	mc.RecordFeed("ios", "since", "main", false, NewFeedEncodedSizes(4096, 0, 0, 0, 0, 0, 0), 0, 0, 0, 0, 0, 0, 0, 0)
	mc.RecordViewMemo(1, 0, 3, 4096, true, 0, 0, 0, 4<<20)
	hc.RecordSessionItemsHTTP("ios", "turns_2", 4096, 2)
	hc.RecordWSBacklog("ios", "initial_turns2", 4096, 4096, 1, 2, 1, false, false)
	hc.RecordWSBroadcast("ios", 4096, 4096, 1, 2, false, false)
	hc.RecordWSOversizedFrame("ios", "items", 600<<10)

	ms := mc.Snapshot()
	hs := hc.Snapshot()
	if ms.Enabled || len(ms.FeedTotal) != 0 || ms.ViewMemo.Requests != 0 {
		t.Fatalf("disabled manager collector recorded data: %+v", ms)
	}
	if hs.Enabled || len(hs.SessionItemsHTTP) != 0 || len(hs.WSBacklog) != 0 || len(hs.WSBroadcast) != 0 || len(hs.WSOversizedFrames) != 0 {
		t.Fatalf("disabled hub collector recorded data: %+v", hs)
	}
}

func TestEncodeFeedResponseByteEquivalence(t *testing.T) {
	type card struct {
		ID   string `json:"id"`
		HTML string `json:"html"`
	}
	makePayload := func(skip bool) map[string]any {
		m := map[string]any{
			"items":            []card{{ID: "1", HTML: `<script>&"hello"</script>` + "\u2028\u2029中文"}},
			"pending_items":    []card{{ID: "p1", HTML: "pending & <1>"}},
			"plans":            map[string]any{"p1": map[string]any{"title": "A & B < C"}},
			"task_cards":       []card(nil),
			"pending_plan_ids": []string{"p1"},
			"next_cursor":      "abc_123",
		}
		if !skip {
			m["views"] = map[string]json.RawMessage{"v1": json.RawMessage(`{"fallback":"<ok>&1"}`)}
			m["view_actions"] = map[string]any{"v1": map[string]any{"done": true}}
			m["view_blocks"] = map[string][]string{"v1": {"k1"}}
		}
		return m
	}
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip=%v", skip), func(t *testing.T) {
			var wantBuf bytes.Buffer
			if err := json.NewEncoder(&wantBuf).Encode(makePayload(skip)); err != nil {
				t.Fatal(err)
			}
			got, sizes, err := EncodeFeedResponse(makePayload(skip), skip)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, wantBuf.Bytes()) {
				t.Fatalf("mismatch:\ngot:  %s\nwant: %s", got, wantBuf.Bytes())
			}
			if sizes.totalBytes != int64(len(bytes.TrimSuffix(wantBuf.Bytes(), []byte("\n")))) {
				t.Fatalf("totalBytes=%d, want %d", sizes.totalBytes, len(wantBuf.Bytes())-1)
			}
			if sizes.taskCardsBytes != int64(len("null")) {
				t.Fatalf("taskCardsBytes=%d, want 4 for null", sizes.taskCardsBytes)
			}
			if !skip && (sizes.viewsBytes == 0 || sizes.viewActionsBytes == 0 || sizes.viewBlocksBytes == 0) {
				t.Fatalf("expected non-zero snapshot sizes: %+v", sizes)
			}
			if skip && (sizes.viewsBytes != 0 || sizes.viewActionsBytes != 0 || sizes.viewBlocksBytes != 0) {
				t.Fatalf("expected zero snapshot sizes when skipSnapshot=true: %+v", sizes)
			}
		})
	}
}

func TestCollectorsConcurrentSafety(t *testing.T) {
	mc := NewManagerCollectorWithOptions(true, MaxBucketsPerTable)
	hc := NewHubCollectorWithOptions(true, MaxBucketsPerTable)
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				mc.RecordFeed(
					"ios", "paginated_first", "main", false,
					NewFeedEncodedSizes(int64((i+1)*1024), 0, 0, int64((i+1)*256), int64((i+1)*512), 0, 0),
					1, 1, 0, 1, time.Duration(i)*time.Millisecond,
					1, 0, 0,
				)
				mc.RecordViewMemo(uint64(id*200+i+1), id%4, 4-(id%4), 4096, false, 0, 8192, 2, 4<<20)
				hc.RecordSessionItemsHTTP("ios", "turns_2", int64((i+1)*2048), i+1)
				hc.RecordWSBacklog("ios", "catchup_since", 4096, 2048, 2, 10, 1, i%10 == 0, false)
				hc.RecordWSBroadcast("web", 1024, 1024, 1, 1, false, false)
				hc.RecordWSOversizedFrame("ios", "items", 600<<10)
				if i%50 == 0 {
					_ = mc.Snapshot()
					_ = hc.Snapshot()
				}
			}
		}(g)
	}
	wg.Wait()

	ms := mc.Snapshot()
	hs := hc.Snapshot()
	if ms.FeedTotal[0].Count != 800 || ms.ViewMemo.Requests != 800 {
		t.Fatalf("unexpected manager counts: feed=%d memo=%d", ms.FeedTotal[0].Count, ms.ViewMemo.Requests)
	}
	if hs.SessionItemsHTTP[0].Count != 800 || hs.WSBacklog[0].Count != 800 || hs.WSBroadcast[0].Deliveries.Count != 800 || hs.WSOversizedFrames[0].Count != 800 {
		t.Fatalf("unexpected hub counts: %+v", hs)
	}
}
