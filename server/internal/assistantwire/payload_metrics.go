package assistantwire

import (
	"time"

	"github.com/nwverse/persona/server/internal/buswire"
)

// TrafficPlatformHeader carries the hub's authoritative observational client platform
// (for example "ios", "web", "macos", "watchos", "unknown") on relayed HTTP requests so
// the manager attributes payload metrics with the same platform classification as the hub.
// The hub strips any caller-supplied value before setting it.
const TrafficPlatformHeader = "X-Persona-Traffic-Platform"

// MethodPayloadMetrics queries the manager's in-memory payload size histograms on demand
// over the bus for GET /api/v1/health/payload-metrics.
const MethodPayloadMetrics = "assistant.payload_metrics"

// PayloadMetricsMethod is the typed bus descriptor for MethodPayloadMetrics.
var PayloadMetricsMethod = buswire.Method[buswire.None, PayloadMetricsSnapshot]{Name: MethodPayloadMetrics}

// PayloadHistogramBucket is one non-cumulative bucket of a fixed-boundary histogram.
// When Inf is true, LE is omitted and the bucket holds values strictly above the largest finite bound.
type PayloadHistogramBucket struct {
	LE    int64 `json:"le,omitempty"`
	Inf   bool  `json:"inf,omitempty"`
	Count int64 `json:"count"`
}

// PayloadThresholds reports exact counts strictly above each byte decision threshold.
type PayloadThresholds struct {
	Over64KiB  int64 `json:"over_64kib"`
	Over256KiB int64 `json:"over_256kib"`
	Over512KiB int64 `json:"over_512kib"`
	Over1MiB   int64 `json:"over_1mib"`
	Over2MiB   int64 `json:"over_2mib"`
}

// PayloadBytesSeries is one low-cardinality byte-size distribution with exact totals,
// threshold exceedance counters, and bucket-interpolated percentiles.
type PayloadBytesSeries struct {
	Platform     string                   `json:"client_platform,omitempty"`
	Mode         string                   `json:"mode,omitempty"`
	ConvCategory string                   `json:"conv_type,omitempty"`
	FrameLabel   string                   `json:"frame_type,omitempty"`
	Count        int64                    `json:"count"`
	SumBytes     int64                    `json:"sum_bytes"`
	MaxBytes     int64                    `json:"max_bytes"`
	SumItems     int64                    `json:"sum_items,omitempty"`
	MaxItems     int64                    `json:"max_items,omitempty"`
	P50Bytes     int64                    `json:"p50_bytes"`
	P95Bytes     int64                    `json:"p95_bytes"`
	P99Bytes     int64                    `json:"p99_bytes"`
	Thresholds   PayloadThresholds        `json:"thresholds"`
	Buckets      []PayloadHistogramBucket `json:"buckets"`
}

// PayloadRatioSeries tracks the P1 task_cards_bytes / feed_total_bytes ratio distribution
// and global byte-weighted share.
type PayloadRatioSeries struct {
	Platform            string                   `json:"client_platform,omitempty"`
	Mode                string                   `json:"feed_mode,omitempty"`
	ConvCategory        string                   `json:"conv_type,omitempty"`
	Count               int64                    `json:"count"`
	SumNumeratorBytes   int64                    `json:"sum_task_cards_bytes"`
	SumDenominatorBytes int64                    `json:"sum_feed_total_bytes"`
	WeightedRatioPct    float64                  `json:"weighted_ratio_pct"`
	MaxRatioPct         float64                  `json:"max_ratio_pct"`
	Over25PctCount      int64                    `json:"over_25pct_count"`
	P50Pct              float64                  `json:"p50_pct"`
	P95Pct              float64                  `json:"p95_pct"`
	P99Pct              float64                  `json:"p99_pct"`
	Buckets             []PayloadHistogramBucket `json:"buckets"`
}

// PayloadDurationSeries tracks P1 task_cards projection latency in microseconds.
type PayloadDurationSeries struct {
	Platform      string                   `json:"client_platform,omitempty"`
	Mode          string                   `json:"feed_mode,omitempty"`
	ConvCategory  string                   `json:"conv_type,omitempty"`
	Count         int64                    `json:"count"`
	SumUS         int64                    `json:"sum_us"`
	MaxUS         int64                    `json:"max_us"`
	Over50MSCount int64                    `json:"over_50ms_count"`
	P50US         int64                    `json:"p50_us"`
	P95US         int64                    `json:"p95_us"`
	P99US         int64                    `json:"p99_us"`
	Buckets       []PayloadHistogramBucket `json:"buckets"`
}

// PayloadSkipSnapshotCount counts feed reads where skipSnapshot was true so they do not
// dilute the views_snapshot_bytes distribution.
type PayloadSkipSnapshotCount struct {
	Platform     string `json:"client_platform,omitempty"`
	Mode         string `json:"feed_mode,omitempty"`
	ConvCategory string `json:"conv_type,omitempty"`
	Count        int64  `json:"count"`
}

// ViewMemoStats reports live and cumulative assistant viewMemo (4 MiB) cache metrics.
type ViewMemoStats struct {
	Requests             int64 `json:"requests"`
	FullHits             int64 `json:"full_hits"`
	PartialHits          int64 `json:"partial_hits"`
	Misses               int64 `json:"misses"`
	ReusedCards          int64 `json:"reused_cards"`
	FetchedCards         int64 `json:"fetched_cards"`
	OversizedSkips       int64 `json:"oversized_skips"`
	LRUEvictions         int64 `json:"lru_evictions"`
	CurrentBytes         int64 `json:"current_bytes"`
	CurrentConvs         int64 `json:"current_conversations"`
	PeakBytes            int64 `json:"peak_bytes"`
	CapBytes             int64 `json:"cap_bytes"`
	MaxConvSnapshotBytes int64 `json:"max_conv_snapshot_bytes"`
}

// PayloadMetricsSnapshot is returned by assistant.payload_metrics and embedded in
// GET /api/v1/health/payload-metrics. It contains only aggregate counts and sizes,
// never conversation IDs, titles, message bodies, user names, device names or tokens.
type PayloadMetricsSnapshot struct {
	Enabled            bool                       `json:"enabled"`
	StartedAt          time.Time                  `json:"started_at"`
	UptimeSeconds      int64                      `json:"uptime_s"`
	FeedTotal          []PayloadBytesSeries       `json:"feed_total_bytes"`
	FeedItems          []PayloadBytesSeries       `json:"feed_items_bytes"`
	FeedPlans          []PayloadBytesSeries       `json:"feed_plans_bytes"`
	TaskCards          []PayloadBytesSeries       `json:"task_cards_bytes"`
	TaskCardsRatio     []PayloadRatioSeries       `json:"task_cards_ratio"`
	TaskCardsDuration  []PayloadDurationSeries    `json:"task_cards_us"`
	ViewsSnapshot      []PayloadBytesSeries       `json:"views_snapshot_bytes"`
	ViewsOnly          []PayloadBytesSeries       `json:"views_bytes"`
	ViewActions        []PayloadBytesSeries       `json:"view_actions_bytes"`
	ViewBlocks         []PayloadBytesSeries       `json:"view_blocks_bytes"`
	FeedSkipSnapshot   []PayloadSkipSnapshotCount `json:"feed_skip_snapshot"`
	ViewMemo           ViewMemoStats              `json:"view_memo"`
	TableOverflowCount int64                      `json:"table_overflow_count"`
}

// PayloadBacklogSeries tracks WS sendBacklog (initial_turns2 / catchup_since) byte sizes,
// multi-page truncation (hit_page_cap), and slow-client queue drops.
type PayloadBacklogSeries struct {
	Platform      string             `json:"client_platform,omitempty"`
	Mode          string             `json:"backlog_mode,omitempty"`
	Count         int64              `json:"count"`
	TotalBytes    PayloadBytesSeries `json:"total_bytes"`
	MaxFrameBytes int64              `json:"max_frame_bytes"`
	SumFrames     int64              `json:"sum_frames"`
	MaxFrames     int64              `json:"max_frames"`
	SumPages      int64              `json:"sum_pages"`
	MaxPages      int64              `json:"max_pages"`
	HitPageCap    int64              `json:"hit_page_cap"`
	HitPageCapPct float64            `json:"hit_page_cap_pct"`
	QueueDropped  int64              `json:"queue_dropped"`
}

// PayloadBroadcastSeries tracks WS itemsToSubscribers realtime deliveries per client platform.
type PayloadBroadcastSeries struct {
	Platform          string             `json:"client_platform,omitempty"`
	Deliveries        PayloadBytesSeries `json:"deliveries"`
	SumFrames         int64              `json:"sum_frames"`
	MaxFrameBytes     int64              `json:"max_frame_bytes"`
	RewriteDowngrades int64              `json:"rewrite_downgrades"`
	QueueDropped      int64              `json:"queue_dropped"`
}

// HubPayloadMetricsSnapshot is Hub's own P3 payload metrics section.
type HubPayloadMetricsSnapshot struct {
	Enabled            bool                     `json:"enabled"`
	StartedAt          time.Time                `json:"started_at"`
	UptimeSeconds      int64                    `json:"uptime_s"`
	SessionItemsHTTP   []PayloadBytesSeries     `json:"session_items_http_bytes"`
	WSBacklog          []PayloadBacklogSeries   `json:"ws_backlog"`
	WSBroadcast        []PayloadBroadcastSeries `json:"ws_broadcast"`
	WSOversizedFrames  []PayloadBytesSeries     `json:"ws_oversized_frames"`
	TableOverflowCount int64                    `json:"table_overflow_count"`
}

// HealthPayloadMetricsResponse is the combined response of GET /api/v1/health/payload-metrics.
type HealthPayloadMetricsResponse struct {
	StartedAt          time.Time                 `json:"started_at"`
	UptimeSeconds      int64                     `json:"uptime_s"`
	AssistantStartedAt time.Time                 `json:"assistant_started_at,omitzero"`
	AssistantUptimeS   int64                     `json:"assistant_uptime_s,omitempty"`
	Hub                HubPayloadMetricsSnapshot `json:"hub"`
	Assistant          *PayloadMetricsSnapshot   `json:"assistant"`
	AssistantErr       string                    `json:"assistant_error,omitempty"`
}
