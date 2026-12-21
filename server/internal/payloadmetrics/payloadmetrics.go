// Package payloadmetrics maintains low-overhead, zero-content, in-memory payload size
// histograms shared by the Hub and Assistant Manager for on-demand local health diagnostics.
//
// It never stores conversation IDs, session IDs, message bodies, titles, usernames,
// device names, or credentials. Every dimension is normalized through a closed allowlist,
// packed into a 4-byte enum key, every table enforces a hard bucket cap, and each collector
// enforces a strict 32 KiB total resident memory budget (accounting for Go SwissTable map
// growth and allocator size classes) with overflow routed to "other".
//
//persona:layer library
package payloadmetrics

import (
	"bytes"
	"cmp"
	"encoding/json"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// EnvVar disables payload metrics collection when set to "0", "false", "off", or "no".
// Collection is enabled by default.
const EnvVar = "PERSONA_PAYLOAD_METRICS"

// MaxBucketsPerTable caps the number of distinct dimension entries kept in any single
// metrics table, including the overflow "other" entry.
const MaxBucketsPerTable = 128

// MaxResidentBytes is the hard resident-memory ceiling (32 KiB) enforced per collector
// across all of its tables combined, including Go SwissTable map growth and size classes.
const MaxResidentBytes = 32 << 10

const (
	thresh64KiB  int64 = 64 << 10
	thresh256KiB int64 = 256 << 10
	thresh512KiB int64 = 512 << 10
	thresh1MiB   int64 = 1 << 20
	thresh2MiB   int64 = 2 << 20
	thresh50MSUS int64 = 50_000

	// Conservative Go runtime allocator size classes (verified against reflect.TypeOf in tests):
	// With a 4-byte dimKey + 8-byte pointer value, each SwissTable slot is 16 B (aligned),
	// so an 8-slot group is 8 (ctrl) + 8*16 = 136 B -> 144 B size class.
	collectorBaseOverhead = 512
	swissGroupAllocBytes  = 144
	swissTableFixedBytes  = 256

	managerSlotAllocBytes  = 768 // actual 680 B -> Go 768 B size class
	viewsGroupAllocBytes   = 512 // actual 512 B -> Go 512 B size class
	byteHistAllocBytes     = 128 // actual 128 B -> Go 128 B size class
	backlogAggAllocBytes   = 192 // actual 184 B -> Go 192 B size class
	broadcastAggAllocBytes = 160 // actual 160 B -> Go 160 B size class
)

// ByteBounds defines the 17 finite upper bounds (<= bound) of the 18-bucket byte histogram.
// Bucket index 17 is +Inf. The boundaries align exactly with P1/P2/P3 decision thresholds
// (64 KiB, 256 KiB, 512 KiB, 1 MiB, 2 MiB, 4 MiB).
var ByteBounds = [17]int64{
	1 << 10,    // 1 KiB
	4 << 10,    // 4 KiB
	16 << 10,   // 16 KiB
	32 << 10,   // 32 KiB
	64 << 10,   // 64 KiB
	128 << 10,  // 128 KiB
	256 << 10,  // 256 KiB
	384 << 10,  // 384 KiB
	512 << 10,  // 512 KiB
	768 << 10,  // 768 KiB
	1 << 20,    // 1 MiB
	1536 << 10, // 1.5 MiB
	2 << 20,    // 2 MiB
	3 << 20,    // 3 MiB
	4 << 20,    // 4 MiB
	8 << 20,    // 8 MiB
	16 << 20,   // 16 MiB
}

// RatioBounds defines the 10 fixed percentage buckets for P1 task_cards ratio:
// 0%, <=5%, <=10%, <=20%, <=30%, <=50%, <=70%, <=85%, <=95%, <=100%.
var RatioBounds = [10]int64{0, 5, 10, 20, 30, 50, 70, 85, 95, 100}

// DurationUSBounds defines the 12 finite microsecond bounds (plus +Inf) for P1 task_cards
// projection latency, aligned on the 50 ms (50,000 us) decision threshold.
var DurationUSBounds = [12]int64{
	100,       // 0.1 ms
	500,       // 0.5 ms
	1_000,     // 1 ms
	2_500,     // 2.5 ms
	5_000,     // 5 ms
	10_000,    // 10 ms
	25_000,    // 25 ms
	50_000,    // 50 ms
	100_000,   // 100 ms
	250_000,   // 250 ms
	500_000,   // 500 ms
	1_000_000, // 1 s
}

// Static allowlist tables backing compact 1-byte enum codes in dimKey.
// Index 0 always represents an unused (empty) dimension.
var platformLabels = [...]string{
	0: "",
	1: "android",
	2: "harmony",
	3: "ios",
	4: "macos",
	5: "other",
	6: "unknown",
	7: "visionos",
	8: "watchos",
	9: "web",
}

var modeLabels = [...]string{
	0:  "",
	1:  "after_seq",
	2:  "before_seq",
	3:  "bounded_default",
	4:  "catchup_since",
	5:  "default_latest",
	6:  "fold_expand",
	7:  "initial_turns2",
	8:  "legacy_full",
	9:  "other",
	10: "paginated_first",
	11: "paginated_next_full",
	12: "paginated_next_nosnap",
	13: "since",
	14: "tail_first",
	15: "tail_older",
	16: "tail_pending",
	17: "turns_2",
	18: "turns_other",
	19: "user_inputs",
	20: "window",
}

var convCategoryLabels = [...]string{
	0: "",
	1: "background",
	2: "direction_lead",
	3: "main",
	4: "ordinary",
	5: "other",
}

var frameLabels = [...]string{
	0:  "",
	1:  "assistant_view",
	2:  "assistant_view_action",
	3:  "assistant_view_block",
	4:  "error",
	5:  "feed_item",
	6:  "interaction",
	7:  "items",
	8:  "live_text",
	9:  "other",
	10: "sessions",
	11: "sessions_delta",
	12: "task_plan",
}

const (
	platOtherCode  uint8 = 5
	modeOtherCode  uint8 = 9
	convOtherCode  uint8 = 5
	frameOtherCode uint8 = 9
)

func platformCode(norm string) uint8 {
	switch norm {
	case "android":
		return 1
	case "harmony":
		return 2
	case "ios":
		return 3
	case "macos":
		return 4
	case "other":
		return 5
	case "unknown":
		return 6
	case "visionos":
		return 7
	case "watchos":
		return 8
	case "web":
		return 9
	default:
		return 6
	}
}

func modeCode(norm string) uint8 {
	switch norm {
	case "after_seq":
		return 1
	case "before_seq":
		return 2
	case "bounded_default":
		return 3
	case "catchup_since":
		return 4
	case "default_latest":
		return 5
	case "fold_expand":
		return 6
	case "initial_turns2":
		return 7
	case "legacy_full":
		return 8
	case "other":
		return 9
	case "paginated_first":
		return 10
	case "paginated_next_full":
		return 11
	case "paginated_next_nosnap":
		return 12
	case "since":
		return 13
	case "tail_first":
		return 14
	case "tail_older":
		return 15
	case "tail_pending":
		return 16
	case "turns_2":
		return 17
	case "turns_other":
		return 18
	case "user_inputs":
		return 19
	case "window":
		return 20
	default:
		return modeOtherCode
	}
}

func convCategoryCode(norm string) uint8 {
	switch norm {
	case "background":
		return 1
	case "direction_lead":
		return 2
	case "main":
		return 3
	case "ordinary":
		return 4
	default:
		return convOtherCode
	}
}

func frameLabelCode(norm string) uint8 {
	switch norm {
	case "assistant_view":
		return 1
	case "assistant_view_action":
		return 2
	case "assistant_view_block":
		return 3
	case "error":
		return 4
	case "feed_item":
		return 5
	case "interaction":
		return 6
	case "items":
		return 7
	case "live_text":
		return 8
	case "other":
		return 9
	case "sessions":
		return 10
	case "sessions_delta":
		return 11
	case "task_plan":
		return 12
	default:
		return frameOtherCode
	}
}

// EnabledFromEnv reports whether payload metrics collection is enabled by PERSONA_PAYLOAD_METRICS.
func EnabledFromEnv() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(EnvVar)))
	switch raw {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// NormalizePlatform maps a client platform hint (or X-Persona-Client prefix) onto a closed
// low-cardinality allowlist. Unknown or oversized inputs always collapse to "unknown".
func NormalizePlatform(raw string) string {
	if len(raw) > 128 {
		return "unknown"
	}
	if head, _, ok := strings.Cut(raw, "/"); ok {
		raw = head
	}
	parts := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(raw)), func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == ' '
	})
	if len(parts) == 0 {
		return "unknown"
	}
	switch parts[0] {
	case "ios", "iphone", "ipad":
		return "ios"
	case "watchos", "watch":
		return "watchos"
	case "macos", "mac":
		return "macos"
	case "android", "harmony", "web", "visionos":
		return parts[0]
	default:
		return "unknown"
	}
}

// NormalizeFeedMode maps a feed read mode onto its closed allowlist.
func NormalizeFeedMode(raw string) string {
	switch raw {
	case "since",
		"paginated_first",
		"paginated_next_full",
		"paginated_next_nosnap",
		"legacy_full",
		"bounded_default",
		"tail_first",
		"tail_older",
		"tail_pending":
		return raw
	default:
		return "other"
	}
}

// ClassifyFeedMode derives the allowlisted feed_mode from parsed feed request flags.
func ClassifyFeedMode(isTail, tailContinuation, hasOlderCursor, hasPendingCursor, incremental, paginated, hasCursor, skipSnapshot, bounded bool) string {
	switch {
	case isTail:
		if !tailContinuation {
			return "tail_first"
		}
		if hasOlderCursor {
			return "tail_older"
		}
		if hasPendingCursor {
			return "tail_pending"
		}
		return "other"
	case incremental:
		return "since"
	case paginated:
		if !hasCursor {
			return "paginated_first"
		}
		if skipSnapshot {
			return "paginated_next_nosnap"
		}
		return "paginated_next_full"
	case bounded:
		return "bounded_default"
	default:
		return "legacy_full"
	}
}

// NormalizeConvCategory maps a conversation category onto its closed allowlist.
func NormalizeConvCategory(raw string) string {
	switch raw {
	case "main", "direction_lead", "background", "ordinary":
		return raw
	default:
		return "other"
	}
}

// ClassifyConvCategory classifies a conversation ID without touching the database.
func ClassifyConvCategory(convID, mainID, bgSupervisorID string, leaders []string) string {
	switch {
	case mainID != "" && convID == mainID:
		return "main"
	case slices.Contains(leaders, convID):
		return "direction_lead"
	case bgSupervisorID != "" && convID == bgSupervisorID:
		return "background"
	default:
		return "ordinary"
	}
}

// NormalizeReadMode maps a Hub HTTP sessionItems read mode onto its closed allowlist.
func NormalizeReadMode(raw string) string {
	switch raw {
	case "turns_2",
		"turns_other",
		"after_seq",
		"before_seq",
		"fold_expand",
		"user_inputs",
		"default_latest",
		"window":
		return raw
	default:
		return "other"
	}
}

// NormalizeBacklogMode maps a Hub WS sendBacklog mode onto its closed allowlist.
func NormalizeBacklogMode(raw string) string {
	switch raw {
	case "initial_turns2", "catchup_since":
		return raw
	default:
		return "other"
	}
}

// NormalizeFrameLabel maps an outbound WebSocket frame type onto a closed allowlist so
// arbitrary strings can never enter the oversized-frame table.
func NormalizeFrameLabel(raw string) string {
	switch raw {
	case "items",
		"sessions",
		"sessions_delta",
		"task_plan",
		"feed_item",
		"assistant_view",
		"assistant_view_action",
		"assistant_view_block",
		"live_text",
		"interaction",
		"error":
		return raw
	default:
		return "other"
	}
}

// dimKey packs up to four closed-allowlist dimensions into 4 bytes (zero pointers in map keys).
type dimKey struct {
	platform     uint8
	mode         uint8
	convCategory uint8
	frameLabel   uint8
}

func (k dimKey) platformStr() string     { return platformLabels[k.platform] }
func (k dimKey) modeStr() string         { return modeLabels[k.mode] }
func (k dimKey) convCategoryStr() string { return convCategoryLabels[k.convCategory] }
func (k dimKey) frameLabelStr() string   { return frameLabels[k.frameLabel] }

var (
	managerOverflowKey  = dimKey{platform: platOtherCode, mode: modeOtherCode, convCategory: convOtherCode}
	hubModeOverflowKey  = dimKey{platform: platOtherCode, mode: modeOtherCode}
	hubPlatOverflowKey  = dimKey{platform: platOtherCode}
	hubFrameOverflowKey = dimKey{platform: platOtherCode, frameLabel: frameOtherCode}
)

func compareDimKey(a, b dimKey) int {
	return cmp.Or(
		cmp.Compare(a.platformStr(), b.platformStr()),
		cmp.Compare(a.modeStr(), b.modeStr()),
		cmp.Compare(a.convCategoryStr(), b.convCategoryStr()),
		cmp.Compare(a.frameLabelStr(), b.frameLabelStr()),
	)
}

func clampBuckets(maxBuckets int) int {
	if maxBuckets < 2 || maxBuckets > MaxBucketsPerTable {
		return MaxBucketsPerTable
	}
	return maxBuckets
}

// swissMapBytes conservatively computes the Go runtime SwissTable backing-array and table
// header allocation for a map[dimKey]*V holding n entries (load factor 7/8, power-of-2 capacity).
func swissMapBytes(n int) int {
	if n <= 0 {
		return 0
	}
	// Minimum capacity C (power of 2, >= 8) such that n <= C*7/8.
	capSlots := 8
	for n > (capSlots*7)/8 {
		capSlots *= 2
	}
	groups := capSlots / 8
	return swissTableFixedBytes + groups*swissGroupAllocBytes
}

func satIncU32(p *uint32) {
	if *p < math.MaxUint32 {
		*p++
	}
}

func satAddInt64(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func clampU32(v int) uint32 {
	if v <= 0 {
		return 0
	}
	if int64(v) > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

// byteHist occupies 128 bytes (8-byte aligned).
type byteHist struct {
	buckets  [len(ByteBounds) + 1]uint32
	count    uint32
	over64K  uint32
	over256K uint32
	over512K uint32
	over1M   uint32
	over2M   uint32
	maxItems uint32
	sumBytes int64
	maxBytes int64
	sumItems int64
}

func (h *byteHist) observe(bytes, items int64) {
	if bytes < 0 {
		bytes = 0
	}
	if items < 0 {
		items = 0
	}
	satIncU32(&h.count)
	h.sumBytes = satAddInt64(h.sumBytes, bytes)
	if bytes > h.maxBytes {
		h.maxBytes = bytes
	}
	h.sumItems = satAddInt64(h.sumItems, items)
	if items > int64(h.maxItems) {
		if items > math.MaxUint32 {
			h.maxItems = math.MaxUint32
		} else {
			h.maxItems = uint32(items)
		}
	}
	if bytes > thresh64KiB {
		satIncU32(&h.over64K)
	}
	if bytes > thresh256KiB {
		satIncU32(&h.over256K)
	}
	if bytes > thresh512KiB {
		satIncU32(&h.over512K)
	}
	if bytes > thresh1MiB {
		satIncU32(&h.over1M)
	}
	if bytes > thresh2MiB {
		satIncU32(&h.over2M)
	}
	satIncU32(&h.buckets[byteBucketIndex(bytes)])
}

func byteBucketIndex(v int64) int {
	for i, b := range ByteBounds {
		if v <= b {
			return i
		}
	}
	return len(ByteBounds)
}

func (h *byteHist) snapshot(k dimKey) assistantwire.PayloadBytesSeries {
	buckets := make([]assistantwire.PayloadHistogramBucket, len(h.buckets))
	for i := range ByteBounds {
		buckets[i] = assistantwire.PayloadHistogramBucket{LE: ByteBounds[i], Count: int64(h.buckets[i])}
	}
	buckets[len(ByteBounds)] = assistantwire.PayloadHistogramBucket{Inf: true, Count: int64(h.buckets[len(ByteBounds)])}
	cnt := int64(h.count)
	return assistantwire.PayloadBytesSeries{
		Platform:     k.platformStr(),
		Mode:         k.modeStr(),
		ConvCategory: k.convCategoryStr(),
		FrameLabel:   k.frameLabelStr(),
		Count:        cnt,
		SumBytes:     h.sumBytes,
		MaxBytes:     h.maxBytes,
		SumItems:     h.sumItems,
		MaxItems:     int64(h.maxItems),
		P50Bytes:     estimateU32Quantile(h.buckets[:], ByteBounds[:], cnt, h.maxBytes, 0.50),
		P95Bytes:     estimateU32Quantile(h.buckets[:], ByteBounds[:], cnt, h.maxBytes, 0.95),
		P99Bytes:     estimateU32Quantile(h.buckets[:], ByteBounds[:], cnt, h.maxBytes, 0.99),
		Thresholds: assistantwire.PayloadThresholds{
			Over64KiB:  int64(h.over64K),
			Over256KiB: int64(h.over256K),
			Over512KiB: int64(h.over512K),
			Over1MiB:   int64(h.over1M),
			Over2MiB:   int64(h.over2M),
		},
		Buckets: buckets,
	}
}

// ratioHist occupies 72 bytes.
type ratioHist struct {
	buckets        [len(RatioBounds)]uint32
	count          uint32
	over25Pct      uint32
	sumNumerator   int64
	sumDenominator int64
	maxRatioPct    float64
}

func (h *ratioHist) observe(numerator, denominator int64) {
	if numerator < 0 {
		numerator = 0
	}
	if denominator < 0 {
		denominator = 0
	}
	satIncU32(&h.count)
	h.sumNumerator = satAddInt64(h.sumNumerator, numerator)
	h.sumDenominator = satAddInt64(h.sumDenominator, denominator)

	var pct float64
	if denominator > 0 {
		pct = float64(numerator) * 100.0 / float64(denominator)
		if pct > 100.0 {
			pct = 100.0
		}
		if pct > h.maxRatioPct {
			h.maxRatioPct = pct
		}
		if over25Pct(numerator, denominator) {
			satIncU32(&h.over25Pct)
		}
	} else if numerator > 0 {
		h.maxRatioPct = 100.0
		satIncU32(&h.over25Pct)
	}
	satIncU32(&h.buckets[ratioBucketIndex(numerator, denominator)])
}

func over25Pct(num, den int64) bool {
	if num <= 0 || den <= 0 {
		return false
	}
	if num <= math.MaxInt64/4 {
		return num*4 >= den
	}
	return float64(num)/float64(den) >= 0.25
}

func ratioBucketIndex(num, den int64) int {
	if num <= 0 {
		return 0
	}
	if den <= 0 {
		return len(RatioBounds) - 1
	}
	useInt := num <= math.MaxInt64/100 && den <= math.MaxInt64/100
	for i := 1; i < len(RatioBounds); i++ {
		bound := RatioBounds[i]
		if useInt {
			if num*100 <= bound*den {
				return i
			}
		} else if float64(num)*100.0 <= float64(bound)*float64(den) {
			return i
		}
	}
	return len(RatioBounds) - 1
}

func (h *ratioHist) snapshot(k dimKey) assistantwire.PayloadRatioSeries {
	buckets := make([]assistantwire.PayloadHistogramBucket, len(RatioBounds))
	for i, bound := range RatioBounds {
		buckets[i] = assistantwire.PayloadHistogramBucket{LE: bound, Count: int64(h.buckets[i])}
	}
	var weighted float64
	if h.sumDenominator > 0 {
		weighted = round2(float64(h.sumNumerator) * 100.0 / float64(h.sumDenominator))
	}
	cnt := int64(h.count)
	return assistantwire.PayloadRatioSeries{
		Platform:            k.platformStr(),
		Mode:                k.modeStr(),
		ConvCategory:        k.convCategoryStr(),
		Count:               cnt,
		SumNumeratorBytes:   h.sumNumerator,
		SumDenominatorBytes: h.sumDenominator,
		WeightedRatioPct:    weighted,
		MaxRatioPct:         round2(h.maxRatioPct),
		Over25PctCount:      int64(h.over25Pct),
		P50Pct:              round2(estimateRatioQuantile(h.buckets[:], cnt, h.maxRatioPct, 0.50)),
		P95Pct:              round2(estimateRatioQuantile(h.buckets[:], cnt, h.maxRatioPct, 0.95)),
		P99Pct:              round2(estimateRatioQuantile(h.buckets[:], cnt, h.maxRatioPct, 0.99)),
		Buckets:             buckets,
	}
}

// durationHist occupies 80 bytes.
type durationHist struct {
	buckets  [len(DurationUSBounds) + 1]uint32
	count    uint32
	over50MS uint32
	sumUS    int64
	maxUS    int64
}

func (h *durationHist) observe(us int64) {
	if us < 0 {
		us = 0
	}
	satIncU32(&h.count)
	h.sumUS = satAddInt64(h.sumUS, us)
	if us > h.maxUS {
		h.maxUS = us
	}
	if us >= thresh50MSUS {
		satIncU32(&h.over50MS)
	}
	idx := len(DurationUSBounds)
	for i, b := range DurationUSBounds {
		if us <= b {
			idx = i
			break
		}
	}
	satIncU32(&h.buckets[idx])
}

func (h *durationHist) snapshot(k dimKey) assistantwire.PayloadDurationSeries {
	buckets := make([]assistantwire.PayloadHistogramBucket, len(h.buckets))
	for i, b := range DurationUSBounds {
		buckets[i] = assistantwire.PayloadHistogramBucket{LE: b, Count: int64(h.buckets[i])}
	}
	buckets[len(DurationUSBounds)] = assistantwire.PayloadHistogramBucket{Inf: true, Count: int64(h.buckets[len(DurationUSBounds)])}
	cnt := int64(h.count)
	return assistantwire.PayloadDurationSeries{
		Platform:      k.platformStr(),
		Mode:          k.modeStr(),
		ConvCategory:  k.convCategoryStr(),
		Count:         cnt,
		SumUS:         h.sumUS,
		MaxUS:         h.maxUS,
		Over50MSCount: int64(h.over50MS),
		P50US:         estimateU32Quantile(h.buckets[:], DurationUSBounds[:], cnt, h.maxUS, 0.50),
		P95US:         estimateU32Quantile(h.buckets[:], DurationUSBounds[:], cnt, h.maxUS, 0.95),
		P99US:         estimateU32Quantile(h.buckets[:], DurationUSBounds[:], cnt, h.maxUS, 0.99),
		Buckets:       buckets,
	}
}

func estimateU32Quantile(buckets []uint32, bounds []int64, total, maxVal int64, q float64) int64 {
	if total <= 0 || maxVal <= 0 {
		return 0
	}
	rank := q * float64(total)
	var cum int64
	for i, raw := range buckets {
		c := int64(raw)
		if c <= 0 {
			continue
		}
		prev := cum
		cum += c
		if float64(cum) < rank {
			continue
		}
		var lower, upper float64
		if i < len(bounds) {
			if i > 0 {
				lower = float64(bounds[i-1])
			}
			upper = float64(bounds[i])
		} else {
			if len(bounds) > 0 {
				lower = float64(bounds[len(bounds)-1])
			}
			upper = float64(maxVal)
			if upper < lower {
				upper = lower
			}
		}
		frac := (rank - float64(prev)) / float64(c)
		if frac < 0 {
			frac = 0
		} else if frac > 1 {
			frac = 1
		}
		est := int64(math.Round(lower + (upper-lower)*frac))
		if est > maxVal {
			est = maxVal
		}
		if est < 0 {
			est = 0
		}
		return est
	}
	return maxVal
}

func estimateRatioQuantile(buckets []uint32, total int64, maxPct, q float64) float64 {
	if total <= 0 || maxPct <= 0 {
		return 0
	}
	rank := q * float64(total)
	var cum int64
	for i, raw := range buckets {
		c := int64(raw)
		if c <= 0 {
			continue
		}
		prev := cum
		cum += c
		if float64(cum) < rank {
			continue
		}
		if i == 0 {
			return 0
		}
		lower := float64(RatioBounds[i-1])
		upper := float64(RatioBounds[i])
		frac := (rank - float64(prev)) / float64(c)
		if frac < 0 {
			frac = 0
		} else if frac > 1 {
			frac = 1
		}
		est := lower + (upper-lower)*frac
		if est > maxPct {
			est = maxPct
		}
		if est < 0 {
			est = 0
		}
		return est
	}
	return maxPct
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// FeedEncodedSizes holds the exact uncompressed JSON byte counts observed during single-pass
// top-level json.RawMessage feed encoding.
type FeedEncodedSizes struct {
	totalBytes       int64
	itemsBytes       int64
	plansBytes       int64
	taskCardsBytes   int64
	viewsBytes       int64
	viewActionsBytes int64
	viewBlocksBytes  int64
}

// NewFeedEncodedSizes constructs FeedEncodedSizes from explicit byte counts (for callers or tests
// that measure fields outside EncodeFeedResponse).
func NewFeedEncodedSizes(total, items, plans, taskCards, views, viewActions, viewBlocks int64) FeedEncodedSizes {
	return FeedEncodedSizes{
		totalBytes:       total,
		itemsBytes:       items,
		plansBytes:       plans,
		taskCardsBytes:   taskCards,
		viewsBytes:       views,
		viewActionsBytes: viewActions,
		viewBlocksBytes:  viewBlocks,
	}
}

// EncodeFeedResponse marshals each measured top-level field of out once into a json.RawMessage,
// replaces out[key] with that raw JSON so the outer json.Encoder copies it without a second
// struct serialization, and returns the exact JSON response bytes (including the trailing
// newline matching apierr.WriteJSON) alongside per-field uncompressed byte counts.
func EncodeFeedResponse(out map[string]any, skipSnapshot bool) ([]byte, FeedEncodedSizes, error) {
	var sizes FeedEncodedSizes
	encodeField := func(key string, dst *int64) error {
		val, ok := out[key]
		if !ok {
			return nil
		}
		if raw, already := val.(json.RawMessage); already {
			if dst != nil {
				*dst = int64(len(raw))
			}
			return nil
		}
		raw, err := json.Marshal(val)
		if err != nil {
			return err
		}
		if dst != nil {
			*dst = int64(len(raw))
		}
		out[key] = json.RawMessage(raw)
		return nil
	}
	if err := encodeField("items", &sizes.itemsBytes); err != nil {
		return nil, FeedEncodedSizes{}, err
	}
	if err := encodeField("pending_items", nil); err != nil {
		return nil, FeedEncodedSizes{}, err
	}
	if err := encodeField("plans", &sizes.plansBytes); err != nil {
		return nil, FeedEncodedSizes{}, err
	}
	if err := encodeField("task_cards", &sizes.taskCardsBytes); err != nil {
		return nil, FeedEncodedSizes{}, err
	}
	if !skipSnapshot {
		if err := encodeField("views", &sizes.viewsBytes); err != nil {
			return nil, FeedEncodedSizes{}, err
		}
		if err := encodeField("view_actions", &sizes.viewActionsBytes); err != nil {
			return nil, FeedEncodedSizes{}, err
		}
		if err := encodeField("view_blocks", &sizes.viewBlocksBytes); err != nil {
			return nil, FeedEncodedSizes{}, err
		}
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(out); err != nil {
		return nil, FeedEncodedSizes{}, err
	}
	body := buf.Bytes()
	sizes.totalBytes = int64(len(bytes.TrimSuffix(body, []byte("\n"))))
	return body, sizes, nil
}

// viewsGroup holds the 4 view-snapshot histograms, allocated lazily only on slots that
// observe !skipSnapshot traffic (512 bytes).
type viewsGroup struct {
	snapshot byteHist
	views    byteHist
	actions  byteHist
	blocks   byteHist
}

// managerSlot consolidates all per-(platform, feed_mode, conv_type) metrics behind a single
// map entry so ManagerCollector shares one unified dimension table under the 32 KiB ceiling.
type managerSlot struct {
	feedTotal         byteHist
	feedItems         byteHist
	feedPlans         byteHist
	taskCards         byteHist
	taskCardsRatio    ratioHist
	taskCardsDuration durationHist
	skipSnapshotCount int64
	views             *viewsGroup
}

// ManagerCollector records Assistant Manager-side P1 (task_cards) and P2 (views snapshot +
// 4 MiB viewMemo) payload metrics with an independent short-held leaf mutex and a strict
// 32 KiB total resident memory cap.
type ManagerCollector struct {
	enabled    bool
	maxBuckets int
	startedAt  time.Time

	mu              sync.Mutex
	slots           map[dimKey]*managerSlot
	viewsCount      int
	viewMemo        assistantwire.ViewMemoStats
	viewMemoLastSeq uint64
	tableOverflow   int64
}

// NewManagerCollector creates a ManagerCollector controlled by PERSONA_PAYLOAD_METRICS.
func NewManagerCollector() *ManagerCollector {
	return NewManagerCollectorWithOptions(EnabledFromEnv(), MaxBucketsPerTable)
}

// NewManagerCollectorWithOptions creates a ManagerCollector with explicit settings (for tests).
// maxBuckets is clamped to [2, MaxBucketsPerTable] and the 32 KiB resident budget is always enforced.
func NewManagerCollectorWithOptions(enabled bool, maxBuckets int) *ManagerCollector {
	return &ManagerCollector{
		enabled:    enabled,
		maxBuckets: clampBuckets(maxBuckets),
		startedAt:  time.Now().UTC(),
		slots:      map[dimKey]*managerSlot{},
	}
}

// Enabled reports whether collection is active.
func (c *ManagerCollector) Enabled() bool {
	return c != nil && c.enabled
}

// projectedBytesWithOverflowLocked returns the worst-case resident bytes assuming the
// overflow slot (with its viewsGroup) will also exist in c.slots.
func (c *ManagerCollector) projectedBytesWithOverflowLocked(addSlots, addViews int) int {
	slotsTotal := len(c.slots) + addSlots
	viewsTotal := c.viewsCount + addViews
	overflow, hasOverflow := c.slots[managerOverflowKey]
	if !hasOverflow {
		slotsTotal++
		viewsTotal++
	} else if overflow.views == nil {
		viewsTotal++
	}
	return collectorBaseOverhead +
		swissMapBytes(slotsTotal) +
		slotsTotal*managerSlotAllocBytes +
		viewsTotal*viewsGroupAllocBytes
}

func (c *ManagerCollector) overflowSlotLocked(needViews bool) *managerSlot {
	slot, ok := c.slots[managerOverflowKey]
	if !ok {
		slot = &managerSlot{}
		c.slots[managerOverflowKey] = slot
	}
	if needViews && slot.views == nil {
		slot.views = &viewsGroup{}
		c.viewsCount++
	}
	return slot
}

func (c *ManagerCollector) resolveManagerSlotLocked(key dimKey, needViews bool) (*managerSlot, *viewsGroup) {
	if slot, ok := c.slots[key]; ok {
		if !needViews {
			return slot, nil
		}
		if slot.views != nil {
			return slot, slot.views
		}
		if key == managerOverflowKey {
			slot.views = &viewsGroup{}
			c.viewsCount++
			return slot, slot.views
		}
		if c.projectedBytesWithOverflowLocked(0, 1) < MaxResidentBytes {
			slot.views = &viewsGroup{}
			c.viewsCount++
			return slot, slot.views
		}
		c.tableOverflow++
		return slot, c.overflowSlotLocked(true).views
	}
	if key == managerOverflowKey {
		slot := c.overflowSlotLocked(needViews)
		return slot, slot.views
	}
	_, hasOverflow := c.slots[managerOverflowKey]
	normalCount := len(c.slots)
	if hasOverflow {
		normalCount--
	}
	addViews := 0
	if needViews {
		addViews = 1
	}
	if normalCount >= c.maxBuckets-1 || c.projectedBytesWithOverflowLocked(1, addViews) >= MaxResidentBytes {
		c.tableOverflow++
		slot := c.overflowSlotLocked(needViews)
		return slot, slot.views
	}
	slot := &managerSlot{}
	if needViews {
		slot.views = &viewsGroup{}
		c.viewsCount++
	}
	c.slots[key] = slot
	return slot, slot.views
}

// RecordFeed records one completed feed HTTP response. totalItemsCount is the total items
// across the response (including pending_items on tail reads); itemsFieldCount is the exact
// item count in out["items"] corresponding to sizes.itemsBytes.
// Safe for concurrent use; never holds any external lock.
func (c *ManagerCollector) RecordFeed(
	platform, feedMode, convCategory string,
	skipSnapshot bool,
	sizes FeedEncodedSizes,
	totalItemsCount, itemsFieldCount, plansCount, taskCardsCount int,
	taskCardsDur time.Duration,
	viewsCount, viewActionsCount, viewBlocksCount int,
) {
	if !c.Enabled() {
		return
	}
	key := dimKey{
		platform:     platformCode(NormalizePlatform(platform)),
		mode:         modeCode(NormalizeFeedMode(feedMode)),
		convCategory: convCategoryCode(NormalizeConvCategory(convCategory)),
	}
	cardBytes := sizes.taskCardsBytes
	if taskCardsCount == 0 {
		cardBytes = 0
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	slot, vg := c.resolveManagerSlotLocked(key, !skipSnapshot)
	slot.feedTotal.observe(sizes.totalBytes, int64(totalItemsCount))
	slot.feedItems.observe(sizes.itemsBytes, int64(itemsFieldCount))
	slot.feedPlans.observe(sizes.plansBytes, int64(plansCount))
	slot.taskCards.observe(cardBytes, int64(taskCardsCount))
	slot.taskCardsRatio.observe(cardBytes, sizes.totalBytes)
	slot.taskCardsDuration.observe(taskCardsDur.Microseconds())

	if skipSnapshot {
		slot.skipSnapshotCount++
		return
	}
	snapBytes := satAddInt64(satAddInt64(sizes.viewsBytes, sizes.viewActionsBytes), sizes.viewBlocksBytes)
	snapItems := int64(viewsCount) + int64(viewActionsCount) + int64(viewBlocksCount)
	vg.snapshot.observe(snapBytes, snapItems)
	vg.views.observe(sizes.viewsBytes, int64(viewsCount))
	vg.actions.observe(sizes.viewActionsBytes, int64(viewActionsCount))
	vg.blocks.observe(sizes.viewBlocksBytes, int64(viewBlocksCount))
}

// RecordViewMemo records one ConversationViews viewMemo lookup and cache update.
// seq is the monotonic non-zero sequence minted under viewMemo.mu so out-of-order concurrent
// callers never overwrite live gauges (CurrentBytes, CurrentConvs, CapBytes) with older readings.
func (c *ManagerCollector) RecordViewMemo(
	seq uint64,
	reusedCards, fetchedCards, convBytes int,
	oversizedSkip bool,
	lruEvictions, currentBytes, currentConvs, capBytes int,
) {
	if !c.Enabled() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	vm := &c.viewMemo
	vm.Requests++
	switch {
	case fetchedCards == 0:
		vm.FullHits++
	case reusedCards > 0:
		vm.PartialHits++
	default:
		vm.Misses++
	}
	if reusedCards > 0 {
		vm.ReusedCards = satAddInt64(vm.ReusedCards, int64(reusedCards))
	}
	if fetchedCards > 0 {
		vm.FetchedCards = satAddInt64(vm.FetchedCards, int64(fetchedCards))
	}
	if oversizedSkip {
		vm.OversizedSkips++
	}
	if lruEvictions > 0 {
		vm.LRUEvictions = satAddInt64(vm.LRUEvictions, int64(lruEvictions))
	}
	if currentBytes >= 0 && int64(currentBytes) > vm.PeakBytes {
		vm.PeakBytes = int64(currentBytes)
	}
	// Accept live gauge updates only for monotonic non-zero seq (with wrap-safe signed diff),
	// or seq==0 solely before any sequenced reading has arrived.
	acceptGauge := false
	if seq > 0 {
		if c.viewMemoLastSeq == 0 || int64(seq-c.viewMemoLastSeq) >= 0 {
			c.viewMemoLastSeq = seq
			acceptGauge = true
		}
	} else if c.viewMemoLastSeq == 0 {
		acceptGauge = true
	}
	if acceptGauge {
		if currentBytes >= 0 {
			vm.CurrentBytes = int64(currentBytes)
		}
		if currentConvs >= 0 {
			vm.CurrentConvs = int64(currentConvs)
		}
		if capBytes > 0 {
			vm.CapBytes = int64(capBytes)
		}
	}
	if int64(convBytes) > vm.MaxConvSnapshotBytes {
		vm.MaxConvSnapshotBytes = int64(convBytes)
	}
}

// Snapshot returns a deterministic, point-in-time read-only copy of all Manager metrics.
func (c *ManagerCollector) Snapshot() assistantwire.PayloadMetricsSnapshot {
	if c == nil {
		return assistantwire.PayloadMetricsSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	keys := sortedKeys(c.slots)
	n := len(keys)
	feedTotal := make([]assistantwire.PayloadBytesSeries, 0, n)
	feedItems := make([]assistantwire.PayloadBytesSeries, 0, n)
	feedPlans := make([]assistantwire.PayloadBytesSeries, 0, n)
	taskCards := make([]assistantwire.PayloadBytesSeries, 0, n)
	taskCardsRatio := make([]assistantwire.PayloadRatioSeries, 0, n)
	taskCardsDur := make([]assistantwire.PayloadDurationSeries, 0, n)
	viewsSnap := make([]assistantwire.PayloadBytesSeries, 0, n)
	viewsOnly := make([]assistantwire.PayloadBytesSeries, 0, n)
	viewActions := make([]assistantwire.PayloadBytesSeries, 0, n)
	viewBlocks := make([]assistantwire.PayloadBytesSeries, 0, n)
	skipSnap := make([]assistantwire.PayloadSkipSnapshotCount, 0, n)

	for _, k := range keys {
		slot := c.slots[k]
		if slot.feedTotal.count > 0 {
			feedTotal = append(feedTotal, slot.feedTotal.snapshot(k))
			feedItems = append(feedItems, slot.feedItems.snapshot(k))
			feedPlans = append(feedPlans, slot.feedPlans.snapshot(k))
			taskCards = append(taskCards, slot.taskCards.snapshot(k))
			taskCardsRatio = append(taskCardsRatio, slot.taskCardsRatio.snapshot(k))
			taskCardsDur = append(taskCardsDur, slot.taskCardsDuration.snapshot(k))
		}
		if slot.views != nil && slot.views.snapshot.count > 0 {
			viewsSnap = append(viewsSnap, slot.views.snapshot.snapshot(k))
			viewsOnly = append(viewsOnly, slot.views.views.snapshot(k))
			viewActions = append(viewActions, slot.views.actions.snapshot(k))
			viewBlocks = append(viewBlocks, slot.views.blocks.snapshot(k))
		}
		if slot.skipSnapshotCount > 0 {
			skipSnap = append(skipSnap, assistantwire.PayloadSkipSnapshotCount{
				Platform:     k.platformStr(),
				Mode:         k.modeStr(),
				ConvCategory: k.convCategoryStr(),
				Count:        slot.skipSnapshotCount,
			})
		}
	}

	return assistantwire.PayloadMetricsSnapshot{
		Enabled:            c.enabled,
		StartedAt:          c.startedAt,
		UptimeSeconds:      max(int64(time.Since(c.startedAt).Seconds()), 0),
		FeedTotal:          feedTotal,
		FeedItems:          feedItems,
		FeedPlans:          feedPlans,
		TaskCards:          taskCards,
		TaskCardsRatio:     taskCardsRatio,
		TaskCardsDuration:  taskCardsDur,
		ViewsSnapshot:      viewsSnap,
		ViewsOnly:          viewsOnly,
		ViewActions:        viewActions,
		ViewBlocks:         viewBlocks,
		FeedSkipSnapshot:   skipSnap,
		ViewMemo:           c.viewMemo,
		TableOverflowCount: c.tableOverflow,
	}
}

// backlogAgg occupies 184 bytes (Go 192 B size class).
type backlogAgg struct {
	totalBytes    byteHist
	maxFrameBytes int64
	sumFrames     int64
	sumPages      int64
	maxFrames     uint32
	maxPages      uint32
	hitPageCap    uint32
	queueDropped  uint32
}

// broadcastAgg occupies 160 bytes (Go 160 B size class).
type broadcastAgg struct {
	deliveries        byteHist
	sumFrames         int64
	maxFrameBytes     int64
	rewriteDowngrades uint32
	queueDropped      uint32
}

// HubCollector records Hub-side P3 payload metrics (HTTP sessionItems, WS sendBacklog,
// WS itemsToSubscribers broadcasts, and >=512 KiB oversized frame warnings) under a shared
// 32 KiB resident memory cap (including SwissTable map growth) and per-table 128-entry ceiling.
type HubCollector struct {
	enabled    bool
	maxBuckets int
	startedAt  time.Time

	mu              sync.Mutex
	sessionItems    map[dimKey]*byteHist
	wsBacklog       map[dimKey]*backlogAgg
	wsBroadcast     map[dimKey]*broadcastAgg
	oversizedFrames map[dimKey]*byteHist
	tableOverflow   int64
}

// NewHubCollector creates a HubCollector controlled by PERSONA_PAYLOAD_METRICS.
func NewHubCollector() *HubCollector {
	return NewHubCollectorWithOptions(EnabledFromEnv(), MaxBucketsPerTable)
}

// NewHubCollectorWithOptions creates a HubCollector with explicit settings (for tests).
// maxBuckets is clamped to [2, MaxBucketsPerTable] and the 32 KiB resident budget is always enforced.
func NewHubCollectorWithOptions(enabled bool, maxBuckets int) *HubCollector {
	return &HubCollector{
		enabled:         enabled,
		maxBuckets:      clampBuckets(maxBuckets),
		startedAt:       time.Now().UTC(),
		sessionItems:    map[dimKey]*byteHist{},
		wsBacklog:       map[dimKey]*backlogAgg{},
		wsBroadcast:     map[dimKey]*broadcastAgg{},
		oversizedFrames: map[dimKey]*byteHist{},
	}
}

// Enabled reports whether collection is active.
func (c *HubCollector) Enabled() bool {
	return c != nil && c.enabled
}

// projectedBytesWithOverflowLocked returns the worst-case resident bytes across all four
// Hub tables assuming each table also retains its overflow "other" entry (including any
// SwissTable power-of-2 bucket growth triggered by inserting that overflow entry).
func (c *HubCollector) projectedBytesWithOverflowLocked(addSession, addBacklog, addBroadcast, addOversized int) int {
	nSession := len(c.sessionItems) + addSession
	if _, ok := c.sessionItems[hubModeOverflowKey]; !ok {
		nSession++
	}
	nBacklog := len(c.wsBacklog) + addBacklog
	if _, ok := c.wsBacklog[hubModeOverflowKey]; !ok {
		nBacklog++
	}
	nBroadcast := len(c.wsBroadcast) + addBroadcast
	if _, ok := c.wsBroadcast[hubPlatOverflowKey]; !ok {
		nBroadcast++
	}
	nOversized := len(c.oversizedFrames) + addOversized
	if _, ok := c.oversizedFrames[hubFrameOverflowKey]; !ok {
		nOversized++
	}
	return collectorBaseOverhead +
		swissMapBytes(nSession) + nSession*byteHistAllocBytes +
		swissMapBytes(nBacklog) + nBacklog*backlogAggAllocBytes +
		swissMapBytes(nBroadcast) + nBroadcast*broadcastAggAllocBytes +
		swissMapBytes(nOversized) + nOversized*byteHistAllocBytes
}

func resolveHubKey[V any](m map[dimKey]*V, key, overflow dimKey, limit int, canGrow bool, overflowCount *int64, initFn func() *V) *V {
	if existing, ok := m[key]; ok {
		return existing
	}
	if key != overflow {
		_, hasOverflow := m[overflow]
		usedNormal := len(m)
		if hasOverflow {
			usedNormal--
		}
		if usedNormal >= limit-1 || !canGrow {
			*overflowCount++
			if existing, ok := m[overflow]; ok {
				return existing
			}
			v := initFn()
			m[overflow] = v
			return v
		}
	}
	v := initFn()
	m[key] = v
	return v
}

// RecordSessionItemsHTTP records one uncompressed HTTP sessionItems response size.
func (c *HubCollector) RecordSessionItemsHTTP(platform, readMode string, bytes int64, items int) {
	if !c.Enabled() {
		return
	}
	key := dimKey{
		platform: platformCode(NormalizePlatform(platform)),
		mode:     modeCode(NormalizeReadMode(readMode)),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	canGrow := c.projectedBytesWithOverflowLocked(1, 0, 0, 0) < MaxResidentBytes
	resolveHubKey(c.sessionItems, key, hubModeOverflowKey, c.maxBuckets, canGrow, &c.tableOverflow, newByteHist).
		observe(bytes, int64(items))
}

// RecordWSBacklog records one completed WS sendBacklog delivery (admitted frames only).
func (c *HubCollector) RecordWSBacklog(
	platform, mode string,
	totalBytes, maxFrameBytes int64,
	frames, items, pages int,
	hitPageCap, queueDropped bool,
) {
	if !c.Enabled() {
		return
	}
	key := dimKey{
		platform: platformCode(NormalizePlatform(platform)),
		mode:     modeCode(NormalizeBacklogMode(mode)),
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	canGrow := c.projectedBytesWithOverflowLocked(0, 1, 0, 0) < MaxResidentBytes
	agg := resolveHubKey(c.wsBacklog, key, hubModeOverflowKey, c.maxBuckets, canGrow, &c.tableOverflow, newBacklogAgg)
	agg.totalBytes.observe(totalBytes, int64(items))
	if maxFrameBytes > agg.maxFrameBytes {
		agg.maxFrameBytes = maxFrameBytes
	}
	if frames > 0 {
		agg.sumFrames = satAddInt64(agg.sumFrames, int64(frames))
		if cf := clampU32(frames); cf > agg.maxFrames {
			agg.maxFrames = cf
		}
	}
	if pages > 0 {
		agg.sumPages = satAddInt64(agg.sumPages, int64(pages))
		if cp := clampU32(pages); cp > agg.maxPages {
			agg.maxPages = cp
		}
	}
	if hitPageCap {
		satIncU32(&agg.hitPageCap)
	}
	if queueDropped {
		satIncU32(&agg.queueDropped)
	}
}

// RecordWSBroadcast records one subscriber delivery in itemsToSubscribers (admitted frames only).
func (c *HubCollector) RecordWSBroadcast(
	platform string,
	totalBytes, maxFrameBytes int64,
	frames, items int,
	rewriteDowngraded, queueDropped bool,
) {
	if !c.Enabled() {
		return
	}
	key := dimKey{platform: platformCode(NormalizePlatform(platform))}
	c.mu.Lock()
	defer c.mu.Unlock()

	canGrow := c.projectedBytesWithOverflowLocked(0, 0, 1, 0) < MaxResidentBytes
	agg := resolveHubKey(c.wsBroadcast, key, hubPlatOverflowKey, c.maxBuckets, canGrow, &c.tableOverflow, newBroadcastAgg)
	agg.deliveries.observe(totalBytes, int64(items))
	if frames > 0 {
		agg.sumFrames = satAddInt64(agg.sumFrames, int64(frames))
	}
	if maxFrameBytes > agg.maxFrameBytes {
		agg.maxFrameBytes = maxFrameBytes
	}
	if rewriteDowngraded {
		satIncU32(&agg.rewriteDowngrades)
	}
	if queueDropped {
		satIncU32(&agg.queueDropped)
	}
}

// RecordWSOversizedFrame records an outbound WebSocket frame that hit the large-frame warning threshold.
func (c *HubCollector) RecordWSOversizedFrame(platform, frameLabel string, bytes int64) {
	if !c.Enabled() {
		return
	}
	key := dimKey{
		platform:   platformCode(NormalizePlatform(platform)),
		frameLabel: frameLabelCode(NormalizeFrameLabel(frameLabel)),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	canGrow := c.projectedBytesWithOverflowLocked(0, 0, 0, 1) < MaxResidentBytes
	resolveHubKey(c.oversizedFrames, key, hubFrameOverflowKey, c.maxBuckets, canGrow, &c.tableOverflow, newByteHist).
		observe(bytes, 1)
}

// Snapshot returns a deterministic, point-in-time read-only copy of all Hub metrics.
func (c *HubCollector) Snapshot() assistantwire.HubPayloadMetricsSnapshot {
	if c == nil {
		return assistantwire.HubPayloadMetricsSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	return assistantwire.HubPayloadMetricsSnapshot{
		Enabled:            c.enabled,
		StartedAt:          c.startedAt,
		UptimeSeconds:      max(int64(time.Since(c.startedAt).Seconds()), 0),
		SessionItemsHTTP:   snapshotByteTable(c.sessionItems),
		WSBacklog:          snapshotBacklogTable(c.wsBacklog),
		WSBroadcast:        snapshotBroadcastTable(c.wsBroadcast),
		WSOversizedFrames:  snapshotByteTable(c.oversizedFrames),
		TableOverflowCount: c.tableOverflow,
	}
}

func newByteHist() *byteHist         { return &byteHist{} }
func newBacklogAgg() *backlogAgg     { return &backlogAgg{} }
func newBroadcastAgg() *broadcastAgg { return &broadcastAgg{} }

func sortedKeys[V any](m map[dimKey]*V) []dimKey {
	keys := make([]dimKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, compareDimKey)
	return keys
}

func snapshotByteTable(m map[dimKey]*byteHist) []assistantwire.PayloadBytesSeries {
	keys := sortedKeys(m)
	out := make([]assistantwire.PayloadBytesSeries, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k].snapshot(k))
	}
	return out
}

func snapshotBacklogTable(m map[dimKey]*backlogAgg) []assistantwire.PayloadBacklogSeries {
	keys := sortedKeys(m)
	out := make([]assistantwire.PayloadBacklogSeries, 0, len(keys))
	for _, k := range keys {
		agg := m[k]
		var pct float64
		if agg.totalBytes.count > 0 {
			pct = round2(float64(agg.hitPageCap) * 100.0 / float64(agg.totalBytes.count))
		}
		out = append(out, assistantwire.PayloadBacklogSeries{
			Platform:      k.platformStr(),
			Mode:          k.modeStr(),
			Count:         int64(agg.totalBytes.count),
			TotalBytes:    agg.totalBytes.snapshot(dimKey{}),
			MaxFrameBytes: agg.maxFrameBytes,
			SumFrames:     agg.sumFrames,
			MaxFrames:     int64(agg.maxFrames),
			SumPages:      agg.sumPages,
			MaxPages:      int64(agg.maxPages),
			HitPageCap:    int64(agg.hitPageCap),
			HitPageCapPct: pct,
			QueueDropped:  int64(agg.queueDropped),
		})
	}
	return out
}

func snapshotBroadcastTable(m map[dimKey]*broadcastAgg) []assistantwire.PayloadBroadcastSeries {
	keys := sortedKeys(m)
	out := make([]assistantwire.PayloadBroadcastSeries, 0, len(keys))
	for _, k := range keys {
		agg := m[k]
		out = append(out, assistantwire.PayloadBroadcastSeries{
			Platform:          k.platformStr(),
			Deliveries:        agg.deliveries.snapshot(dimKey{}),
			SumFrames:         agg.sumFrames,
			MaxFrameBytes:     agg.maxFrameBytes,
			RewriteDowngrades: int64(agg.rewriteDowngrades),
			QueueDropped:      int64(agg.queueDropped),
		})
	}
	return out
}
