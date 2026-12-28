package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ispSettingAdaptiveRoutingKey = "_user_adaptive_routing"

	adaptiveBucketOffpeak = "offpeak"
	adaptiveBucketPeak    = "peak"

	adaptiveDefaultPeakStart = "19:30"
	adaptiveDefaultPeakEnd   = "00:30"

	adaptiveBaseScore        = 100.0
	adaptiveMinScore         = 10.0
	adaptiveMaxScore         = 120.0
	adaptiveTierHealthyMin   = 70.0
	adaptiveTierDegradedMin  = 45.0
	adaptiveDecayHalfLifeHrs = 72.0 // ~3 days natural recovery across evenings

	adaptiveRetryMinDelay     = 8 * time.Second
	adaptiveRetryMaxDelay     = 45 * time.Second
	adaptiveRetryMaxBytes     = 256 << 10 // < 256 KiB delivered => treated as failed start / blackhole
	adaptiveRetryMinRangeEnd  = 1 << 20   // bounded small header probes (< 1 MiB) are not playback starts
	adaptiveMaxQualityEntries = 4096
	adaptiveMaxPendingTrack   = 2048
)

const adaptiveRoutingSchemaSQL = `
CREATE TABLE IF NOT EXISTS user_node_quality (
	share_user_id INTEGER NOT NULL REFERENCES share_users(id) ON DELETE CASCADE,
	isp_group TEXT NOT NULL,
	node_id INTEGER NOT NULL,
	time_bucket TEXT NOT NULL,
	score REAL NOT NULL DEFAULT 100,
	avg_rtt_ms INTEGER NOT NULL DEFAULT -1,
	retrans_rate REAL NOT NULL DEFAULT 0,
	avg_bps INTEGER NOT NULL DEFAULT 0,
	good_samples INTEGER NOT NULL DEFAULT 0,
	bad_samples INTEGER NOT NULL DEFAULT 0,
	last_reason TEXT NOT NULL DEFAULT '',
	last_event_ms INTEGER NOT NULL DEFAULT 0,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY(share_user_id, isp_group, node_id, time_bucket)
);
CREATE INDEX IF NOT EXISTS idx_user_node_quality_updated
	ON user_node_quality(last_event_ms DESC);
`

func ensureAdaptiveRoutingSchema(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, adaptiveRoutingSchemaSQL); err != nil {
		return err
	}
	// Default enabled=1 with 19:30-00:30 peak window when no setting row exists yet.
	_, err := conn.ExecContext(ctx,
		`INSERT OR IGNORE INTO isp_group_settings(isp_group, block_connect, strategy) VALUES(?, 1, ?)`,
		ispSettingAdaptiveRoutingKey, adaptiveDefaultPeakStart+"-"+adaptiveDefaultPeakEnd,
	)
	return err
}

// ---------------------------------------------------------------------------
// Quality event wire DTO (Edge Agent -> Master heartbeat)

type agentQualityEvent struct {
	ShareUserID int64   `json:"share_user_id"`
	SiteID      int64   `json:"site_id,omitempty"`
	ClientIP    string  `json:"client_ip,omitempty"`
	ISPGroup    string  `json:"isp_group,omitempty"`
	Status      string  `json:"status"` // "good", "bad", "stalled"
	Reason      string  `json:"reason,omitempty"`
	RTTMs       int     `json:"rtt_ms"`
	RetransRate float64 `json:"retrans_rate"`
	AvgBps      int64   `json:"avg_bps"`
	BytesSent   int64   `json:"bytes_sent,omitempty"`
	DurationMs  int64   `json:"duration_ms,omitempty"`
	AtUnix      int64   `json:"at_unix,omitempty"`
}

// ---------------------------------------------------------------------------
// Time-bucket helpers (平峰 / 晚高峰)

func parseAdaptiveHHMMMinutes(raw string) (string, int, bool) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ":")
	if len(parts) != 2 || len(parts[0]) == 0 || len(parts[0]) > 2 || len(parts[1]) != 2 {
		return "", 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return "", 0, false
	}
	return fmt.Sprintf("%02d:%02d", h, m), h*60 + m, true
}

func parseAdaptivePeakWindow(raw string) (startStr, endStr string, startMin, endMin int) {
	startStr = adaptiveDefaultPeakStart
	endStr = adaptiveDefaultPeakEnd
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) == 2 {
		sNorm, sMin, sOK := parseAdaptiveHHMMMinutes(parts[0])
		eNorm, eMin, eOK := parseAdaptiveHHMMMinutes(parts[1])
		if sOK && eOK && sMin != eMin {
			return sNorm, eNorm, sMin, eMin
		}
	}
	_, sMin, _ := parseAdaptiveHHMMMinutes(startStr)
	_, eMin, _ := parseAdaptiveHHMMMinutes(endStr)
	return startStr, endStr, sMin, eMin
}

func normalizeAdaptivePeakWindowInputs(startRaw, endRaw string) (string, string, error) {
	sNorm, sMin, sOK := parseAdaptiveHHMMMinutes(startRaw)
	if !sOK {
		return "", "", fmt.Errorf("晚高峰开始时间格式无效，请使用 HH:MM")
	}
	eNorm, eMin, eOK := parseAdaptiveHHMMMinutes(endRaw)
	if !eOK {
		return "", "", fmt.Errorf("晚高峰结束时间格式无效，请使用 HH:MM")
	}
	if sMin == eMin {
		return "", "", fmt.Errorf("晚高峰开始与结束时间不能相同")
	}
	return sNorm, eNorm, nil
}

func classifyAdaptiveTimeBucket(now time.Time, peakStartMin, peakEndMin int) string {
	local := now.In(routeScheduleBeijingLoc)
	cur := local.Hour()*60 + local.Minute()
	if peakStartMin < peakEndMin {
		if cur >= peakStartMin && cur < peakEndMin {
			return adaptiveBucketPeak
		}
		return adaptiveBucketOffpeak
	}
	// Overnight range (e.g. 19:30 - 00:30).
	if cur >= peakStartMin || cur < peakEndMin {
		return adaptiveBucketPeak
	}
	return adaptiveBucketOffpeak
}

func adaptiveBucketLabel(bucket string) string {
	if bucket == adaptiveBucketPeak {
		return "晚高峰"
	}
	return "平峰"
}

// ---------------------------------------------------------------------------
// Scoring, decay & health tiering

type adaptiveScoreKey struct {
	userID   int64
	ispGroup string
	nodeID   int64
	bucket   string
}

type userNodeQualityEntry struct {
	score       float64
	avgRTTMs    int
	retransRate float64
	avgBps      int64
	goodSamples int
	badSamples  int
	lastReason  string
	lastEventMS int64
}

func effectiveAdaptiveScoreAt(e userNodeQualityEntry, now time.Time) float64 {
	if e.lastEventMS <= 0 {
		return adaptiveBaseScore
	}
	ageHrs := now.Sub(time.UnixMilli(e.lastEventMS)).Hours()
	if ageHrs <= 0 {
		return clampAdaptiveScore(e.score)
	}
	decay := math.Pow(0.5, ageHrs/adaptiveDecayHalfLifeHrs)
	eff := adaptiveBaseScore + (e.score-adaptiveBaseScore)*decay
	return clampAdaptiveScore(eff)
}

func clampAdaptiveScore(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return adaptiveBaseScore
	}
	if v < adaptiveMinScore {
		return adaptiveMinScore
	}
	if v > adaptiveMaxScore {
		return adaptiveMaxScore
	}
	return math.Round(v*10) / 10
}

// adaptiveHealthTier maps a decayed score into 3 clear tiers:
//
//	0 = healthy (>= 70), 1 = degraded (45..70), 2 = severe (< 45).
func adaptiveHealthTier(effectiveScore float64) int {
	if effectiveScore >= adaptiveTierHealthyMin {
		return 0
	}
	if effectiveScore >= adaptiveTierDegradedMin {
		return 1
	}
	return 2
}

func adaptiveHealthTierName(tier int) string {
	switch tier {
	case 0:
		return "healthy"
	case 1:
		return "degraded"
	default:
		return "severe"
	}
}

// ---------------------------------------------------------------------------
// Pending dispatch tracking (Zero-byte rapid retry / blackhole detection)

type adaptiveDispatchKey struct {
	userID   int64
	siteID   int64
	mediaKey string
}

type adaptiveDispatchRecord struct {
	nodeID          int64
	ispGroup        string
	dispatchedAt    time.Time
	bytesAtDispatch int64
}

type adaptiveUserNodeKey struct {
	userID int64
	nodeID int64
}

// ---------------------------------------------------------------------------
// Runtime state (leaf lock: NEVER acquires edgeNodeRuntime.mu or shareUserRuntime.mu)

type userAdaptiveRoutingRuntime struct {
	db *DB

	persistMu sync.Mutex

	mu           sync.RWMutex
	enabled      bool
	peakStart    string
	peakEnd      string
	peakStartMin int
	peakEndMin   int

	scores     map[adaptiveScoreKey]userNodeQualityEntry
	dispatches map[adaptiveDispatchKey]adaptiveDispatchRecord
	userBytes  map[adaptiveUserNodeKey]int64
}

func newUserAdaptiveRoutingRuntime(db *DB) *userAdaptiveRoutingRuntime {
	sStr, eStr, sMin, eMin := parseAdaptivePeakWindow("")
	rt := &userAdaptiveRoutingRuntime{
		db:           db,
		enabled:      true,
		peakStart:    sStr,
		peakEnd:      eStr,
		peakStartMin: sMin,
		peakEndMin:   eMin,
		scores:       make(map[adaptiveScoreKey]userNodeQualityEntry),
		dispatches:   make(map[adaptiveDispatchKey]adaptiveDispatchRecord),
		userBytes:    make(map[adaptiveUserNodeKey]int64),
	}
	rt.reloadFromDB()
	return rt
}

func (a *userAdaptiveRoutingRuntime) reloadFromDB() {
	if a == nil || a.db == nil || a.db.db == nil {
		return
	}
	enabled := true
	peakRaw := adaptiveDefaultPeakStart + "-" + adaptiveDefaultPeakEnd
	var bc int
	var strat string
	if err := a.db.db.QueryRow(
		`SELECT block_connect, strategy FROM isp_group_settings WHERE isp_group=?`,
		ispSettingAdaptiveRoutingKey,
	).Scan(&bc, &strat); err == nil {
		enabled = bc != 0
		if strings.TrimSpace(strat) != "" {
			peakRaw = strat
		}
	}
	sStr, eStr, sMin, eMin := parseAdaptivePeakWindow(peakRaw)

	loaded := make(map[adaptiveScoreKey]userNodeQualityEntry)
	rows, err := a.db.db.Query(
		`SELECT share_user_id, isp_group, node_id, time_bucket, score, avg_rtt_ms, retrans_rate, avg_bps, good_samples, bad_samples, last_reason, last_event_ms
		 FROM user_node_quality
		 ORDER BY last_event_ms DESC
		 LIMIT ?`,
		adaptiveMaxQualityEntries,
	)
	if err == nil {
		for rows.Next() {
			var k adaptiveScoreKey
			var e userNodeQualityEntry
			if rows.Scan(&k.userID, &k.ispGroup, &k.nodeID, &k.bucket, &e.score, &e.avgRTTMs, &e.retransRate, &e.avgBps, &e.goodSamples, &e.badSamples, &e.lastReason, &e.lastEventMS) == nil {
				loaded[k] = e
			}
		}
		rows.Close()
	}

	a.mu.Lock()
	a.enabled = enabled
	a.peakStart = sStr
	a.peakEnd = eStr
	a.peakStartMin = sMin
	a.peakEndMin = eMin
	a.scores = loaded
	a.mu.Unlock()
}

func (a *userAdaptiveRoutingRuntime) reloadConfigOnly() {
	if a == nil || a.db == nil || a.db.db == nil {
		return
	}
	enabled := true
	peakRaw := adaptiveDefaultPeakStart + "-" + adaptiveDefaultPeakEnd
	var bc int
	var strat string
	if err := a.db.db.QueryRow(
		`SELECT block_connect, strategy FROM isp_group_settings WHERE isp_group=?`,
		ispSettingAdaptiveRoutingKey,
	).Scan(&bc, &strat); err == nil {
		enabled = bc != 0
		if strings.TrimSpace(strat) != "" {
			peakRaw = strat
		}
	}
	sStr, eStr, sMin, eMin := parseAdaptivePeakWindow(peakRaw)
	a.mu.Lock()
	a.enabled = enabled
	a.peakStart = sStr
	a.peakEnd = eStr
	a.peakStartMin = sMin
	a.peakEndMin = eMin
	a.mu.Unlock()
}

func (a *userAdaptiveRoutingRuntime) settingsSnapshot(now time.Time) (enabled bool, peakStart, peakEnd, currentBucket string, degradedCount int) {
	if a == nil {
		return false, adaptiveDefaultPeakStart, adaptiveDefaultPeakEnd, adaptiveBucketOffpeak, 0
	}
	a.mu.RLock()
	enabled = a.enabled
	peakStart = a.peakStart
	peakEnd = a.peakEnd
	currentBucket = classifyAdaptiveTimeBucket(now, a.peakStartMin, a.peakEndMin)
	for k, e := range a.scores {
		if k.bucket != currentBucket {
			continue
		}
		if adaptiveHealthTier(effectiveAdaptiveScoreAt(e, now)) > 0 {
			degradedCount++
		}
	}
	a.mu.RUnlock()
	return enabled, peakStart, peakEnd, currentBucket, degradedCount
}

func (a *userAdaptiveRoutingRuntime) currentBucket(now time.Time) string {
	if a == nil {
		return adaptiveBucketOffpeak
	}
	a.mu.RLock()
	sMin, eMin := a.peakStartMin, a.peakEndMin
	a.mu.RUnlock()
	return classifyAdaptiveTimeBucket(now, sMin, eMin)
}

func (a *userAdaptiveRoutingRuntime) isEnabled() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	en := a.enabled
	a.mu.RUnlock()
	return en
}

// recordUserNodeTraffic adds delivered outbound bytes for (userID, nodeID) so
// zero-byte rapid retry detection knows whether the previous dispatch actually streamed.
func (a *userAdaptiveRoutingRuntime) recordUserNodeTraffic(userID, nodeID, bytesOut int64) {
	if a == nil || userID <= 0 || nodeID < 0 || bytesOut <= 0 {
		return
	}
	a.mu.Lock()
	if len(a.userBytes) > adaptiveMaxQualityEntries {
		a.userBytes = make(map[adaptiveUserNodeKey]int64)
		// Reset pending dispatches alongside userBytes so no dispatch can see a negative delta.
		a.dispatches = make(map[adaptiveDispatchKey]adaptiveDispatchRecord)
	}
	a.userBytes[adaptiveUserNodeKey{userID: userID, nodeID: nodeID}] += bytesOut
	a.mu.Unlock()
}

// scoreFor returns the decayed effective score and health tier for (userID, ispGroup, nodeID)
// in the active time bucket (offpeak vs peak).
func (a *userAdaptiveRoutingRuntime) scoreFor(userID int64, ispGroup string, nodeID int64, now time.Time) (score float64, tier int) {
	if a == nil || userID <= 0 || ispGroup == "" {
		return adaptiveBaseScore, 0
	}
	a.mu.RLock()
	if !a.enabled {
		a.mu.RUnlock()
		return adaptiveBaseScore, 0
	}
	bucket := classifyAdaptiveTimeBucket(now, a.peakStartMin, a.peakEndMin)
	e, ok := a.scores[adaptiveScoreKey{userID: userID, ispGroup: ispGroup, nodeID: nodeID, bucket: bucket}]
	a.mu.RUnlock()
	if !ok {
		return adaptiveBaseScore, 0
	}
	eff := effectiveAdaptiveScoreAt(e, now)
	return eff, adaptiveHealthTier(eff)
}

// filterBalanceCandidates filters candidates to the healthiest available adaptive tier
// for (userID, ispGroup, now). When all nodes are degraded (bestTier > 0), sorts by
// highest effective score first; when healthy nodes exist (bestTier == 0), preserves
// exact configured drag-sort order. Also drops stickiness if stickyNodeID degraded.
func (a *userAdaptiveRoutingRuntime) filterBalanceCandidates(
	candidates []balanceCandidate,
	userID int64,
	ispGroup string,
	stickyNodeID int64,
	hasSticky bool,
	now time.Time,
) ([]balanceCandidate, bool) {
	if a == nil || userID <= 0 || ispGroup == "" || len(candidates) <= 1 || !a.isEnabled() {
		return candidates, hasSticky
	}
	type scored struct {
		cand  balanceCandidate
		idx   int
		score float64
		tier  int
	}
	items := make([]scored, len(candidates))
	bestTier := 99
	for i, c := range candidates {
		sc, tr := a.scoreFor(userID, ispGroup, c.nodeID, now)
		items[i] = scored{cand: c, idx: i, score: sc, tier: tr}
		if tr < bestTier {
			bestTier = tr
		}
	}
	filtered := make([]scored, 0, len(items))
	stickyStillInBest := false
	for _, it := range items {
		if it.tier == bestTier {
			filtered = append(filtered, it)
			if hasSticky && it.cand.nodeID == stickyNodeID {
				stickyStillInBest = true
			}
		}
	}
	if len(filtered) == 0 {
		return candidates, hasSticky
	}
	if bestTier > 0 {
		// All nodes degraded: pick the least-bad node first, breaking ties by drag-sort order.
		sort.SliceStable(filtered, func(i, j int) bool {
			if filtered[i].score != filtered[j].score {
				return filtered[i].score > filtered[j].score
			}
			return filtered[i].idx < filtered[j].idx
		})
	}
	out := make([]balanceCandidate, len(filtered))
	for i, it := range filtered {
		out[i] = it.cand
	}
	return out, hasSticky && stickyStillInBest
}

// pickPriorityCandidate selects the highest-priority routable node in the best
// adaptive health tier for (userID, ispGroup, now).
func (a *userAdaptiveRoutingRuntime) pickPriorityCandidate(
	candidates []balanceCandidate,
	userID int64,
	ispGroup string,
	now time.Time,
) *balanceCandidate {
	if len(candidates) == 0 {
		return nil
	}
	if a == nil || userID <= 0 || ispGroup == "" || len(candidates) == 1 || !a.isEnabled() {
		return &candidates[0]
	}
	bestIdx := 0
	bestScore, bestTier := a.scoreFor(userID, ispGroup, candidates[0].nodeID, now)
	for i := 1; i < len(candidates); i++ {
		sc, tr := a.scoreFor(userID, ispGroup, candidates[i].nodeID, now)
		if tr < bestTier {
			bestIdx, bestScore, bestTier = i, sc, tr
			continue
		}
		// If every node is degraded (tier > 0), prefer the least-bad score.
		if tr == bestTier && bestTier > 0 && sc > bestScore {
			bestIdx, bestScore = i, sc
		}
	}
	return &candidates[bestIdx]
}

// checkAndPenalizeRapidZeroByteRetry detects when a user/player retries the start of
// the exact same video within 4-45s after a previous dispatch to node A that produced
// virtually zero bytes (< 256 KiB), indicating a blackhole/handshake failure on node A.
func (a *userAdaptiveRoutingRuntime) checkAndPenalizeRapidZeroByteRetry(
	userID, siteID int64,
	ispGroup string,
	mediaKey string,
	isStartOfStream bool,
	now time.Time,
) (penalizedNodeID int64, penalized bool) {
	if a == nil || userID <= 0 || siteID <= 0 || ispGroup == "" || mediaKey == "" || !isStartOfStream || !a.isEnabled() {
		return 0, false
	}
	key := adaptiveDispatchKey{userID: userID, siteID: siteID, mediaKey: mediaKey}
	a.mu.RLock()
	prev, ok := a.dispatches[key]
	curBytes := int64(0)
	if ok {
		curBytes = a.userBytes[adaptiveUserNodeKey{userID: userID, nodeID: prev.nodeID}]
	}
	a.mu.RUnlock()
	if !ok || prev.ispGroup != ispGroup || prev.nodeID <= 0 {
		return 0, false
	}
	elapsed := now.Sub(prev.dispatchedAt)
	if elapsed < adaptiveRetryMinDelay || elapsed > adaptiveRetryMaxDelay {
		return 0, false
	}
	if curBytes < prev.bytesAtDispatch {
		// Counter was reset between dispatch and retry; do not treat as zero-byte blackhole.
		return 0, false
	}
	delivered := curBytes - prev.bytesAtDispatch
	if delivered >= adaptiveRetryMaxBytes {
		return 0, false
	}
	a.recordQualityEvent(userID, ispGroup, prev.nodeID, "blackhole", "起播无响应快速重拉", -1, 0, 0, now)
	return prev.nodeID, true
}

func (a *userAdaptiveRoutingRuntime) recordDispatch(userID, siteID int64, ispGroup, mediaKey string, nodeID int64, isStartOfStream bool, now time.Time) {
	// Only track remote edge nodes (nodeID > 0); Master direct playback emits no
	// edge quality samples and must not be auto-trapped in blackhole state.
	if a == nil || userID <= 0 || siteID <= 0 || nodeID <= 0 || ispGroup == "" || mediaKey == "" || !isStartOfStream {
		return
	}
	key := adaptiveDispatchKey{userID: userID, siteID: siteID, mediaKey: mediaKey}
	a.mu.Lock()
	if len(a.dispatches) >= adaptiveMaxPendingTrack {
		cutoff := now.Add(-2 * adaptiveRetryMaxDelay)
		for k, v := range a.dispatches {
			if v.dispatchedAt.Before(cutoff) {
				delete(a.dispatches, k)
			}
		}
		if len(a.dispatches) >= adaptiveMaxPendingTrack {
			a.dispatches = make(map[adaptiveDispatchKey]adaptiveDispatchRecord)
		}
	}
	curBytes := a.userBytes[adaptiveUserNodeKey{userID: userID, nodeID: nodeID}]
	a.dispatches[key] = adaptiveDispatchRecord{
		nodeID:          nodeID,
		ispGroup:        ispGroup,
		dispatchedAt:    now,
		bytesAtDispatch: curBytes,
	}
	a.mu.Unlock()
}

// recordQualityEvent updates (userID, ispGroup, nodeID, timeBucket) with EWMA metrics
// and persists asynchronously/directly to SQLite.
func (a *userAdaptiveRoutingRuntime) recordQualityEvent(
	userID int64,
	ispGroup string,
	nodeID int64,
	status string,
	reason string,
	rttMs int,
	retransRate float64,
	avgBps int64,
	now time.Time,
) {
	if a == nil || userID <= 0 || ispGroup == "" || nodeID < 0 {
		return
	}
	status = strings.ToLower(strings.TrimSpace(status))
	if status != "good" && status != "bad" && status != "stalled" && status != "blackhole" {
		return
	}
	if !validISPGroup(ispGroup) {
		ispGroup = ispGroupOther
	}
	if math.IsNaN(retransRate) || math.IsInf(retransRate, 0) {
		retransRate = -1
	} else if retransRate > 1.0 {
		retransRate = 1.0
	}
	if rttMs > 60000 {
		rttMs = 60000
	}
	if avgBps < 0 {
		avgBps = 0
	} else if avgBps > 100_000_000_000 {
		avgBps = 100_000_000_000
	}
	reason = sanitizeAdaptiveReason(reason)
	if now.IsZero() {
		now = routeScheduleNow()
	}
	a.mu.Lock()
	if !a.enabled {
		a.mu.Unlock()
		return
	}
	bucket := classifyAdaptiveTimeBucket(now, a.peakStartMin, a.peakEndMin)
	key := adaptiveScoreKey{userID: userID, ispGroup: ispGroup, nodeID: nodeID, bucket: bucket}
	cur, existed := a.scores[key]
	eff := adaptiveBaseScore
	if existed {
		eff = effectiveAdaptiveScoreAt(cur, now)
	} else {
		cur.avgRTTMs = -1
	}

	switch status {
	case "good":
		if eff < adaptiveBaseScore {
			cur.score = clampAdaptiveScore(math.Min(adaptiveBaseScore+5, eff+18))
		} else {
			cur.score = clampAdaptiveScore(eff + 8)
		}
		cur.goodSamples++
		if reason == "" {
			reason = "播放流畅"
		}
	case "bad":
		cur.score = clampAdaptiveScore(eff - 40)
		cur.badSamples++
		if reason == "" {
			reason = "高重传/吞吐偏低"
		}
	case "stalled":
		cur.score = clampAdaptiveScore(eff - 55)
		cur.badSamples++
		if reason == "" {
			reason = "起播卡顿告警"
		}
	case "blackhole":
		cur.score = clampAdaptiveScore(eff - 60)
		cur.badSamples++
		if reason == "" {
			reason = "起播无响应自动换线"
		}
	}

	if rttMs >= 0 {
		if cur.avgRTTMs < 0 {
			cur.avgRTTMs = rttMs
		} else {
			cur.avgRTTMs = int(math.Round(float64(cur.avgRTTMs)*0.6 + float64(rttMs)*0.4))
		}
	}
	if retransRate >= 0 && status != "blackhole" {
		if cur.goodSamples+cur.badSamples <= 1 {
			cur.retransRate = math.Round(retransRate*10000) / 10000
		} else {
			cur.retransRate = math.Round((cur.retransRate*0.6+retransRate*0.4)*10000) / 10000
		}
	}
	if avgBps > 0 {
		if cur.avgBps <= 0 {
			cur.avgBps = avgBps
		} else {
			cur.avgBps = int64(float64(cur.avgBps)*0.6 + float64(avgBps)*0.4)
		}
	}
	cur.lastReason = reason
	cur.lastEventMS = now.UnixMilli()

	if !existed && len(a.scores) >= adaptiveMaxQualityEntries {
		// Evict oldest entry to keep hard memory bound.
		var oldestKey adaptiveScoreKey
		var oldestMS int64 = math.MaxInt64
		for k, v := range a.scores {
			if v.lastEventMS < oldestMS {
				oldestMS = v.lastEventMS
				oldestKey = k
			}
		}
		if oldestMS < math.MaxInt64 {
			delete(a.scores, oldestKey)
		}
	}
	a.scores[key] = cur
	a.mu.Unlock()

	if status != "good" {
		log.Printf("[adaptive-route] user #%d isp=%s bucket=%s node=#%d status=%s score=%.1f reason=%s (rtt=%dms retrans=%.2f%% bps=%d)",
			userID, ispGroup, bucket, nodeID, status, cur.score, reason, rttMs, retransRate*100, avgBps)
	}

	if a.db != nil && a.db.db != nil {
		a.persistMu.Lock()
		a.mu.RLock()
		latest, stillExists := a.scores[key]
		a.mu.RUnlock()
		if stillExists {
			_, _ = a.db.db.Exec(
				`INSERT INTO user_node_quality(
					share_user_id, isp_group, node_id, time_bucket,
					score, avg_rtt_ms, retrans_rate, avg_bps,
					good_samples, bad_samples, last_reason, last_event_ms, updated_at
				) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)
				ON CONFLICT(share_user_id, isp_group, node_id, time_bucket) DO UPDATE SET
					score=excluded.score,
					avg_rtt_ms=excluded.avg_rtt_ms,
					retrans_rate=excluded.retrans_rate,
					avg_bps=excluded.avg_bps,
					good_samples=excluded.good_samples,
					bad_samples=excluded.bad_samples,
					last_reason=excluded.last_reason,
					last_event_ms=excluded.last_event_ms,
					updated_at=CURRENT_TIMESTAMP`,
				key.userID, key.ispGroup, key.nodeID, key.bucket,
				latest.score, latest.avgRTTMs, latest.retransRate, latest.avgBps,
				latest.goodSamples, latest.badSamples, latest.lastReason, latest.lastEventMS,
			)
		}
		a.persistMu.Unlock()
	}
}

func sanitizeAdaptiveReason(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		count++
		if count >= 128 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func (a *userAdaptiveRoutingRuntime) clearScores(userID, nodeID int64) (int64, error) {
	if a == nil {
		return 0, nil
	}
	a.mu.Lock()
	for k := range a.scores {
		if (userID <= 0 || k.userID == userID) && (nodeID < 0 || k.nodeID == nodeID) {
			delete(a.scores, k)
		}
	}
	a.dispatches = make(map[adaptiveDispatchKey]adaptiveDispatchRecord)
	a.mu.Unlock()

	if a.db == nil || a.db.db == nil {
		return 0, nil
	}
	var res sql.Result
	var err error
	switch {
	case userID > 0 && nodeID >= 0:
		res, err = a.db.db.Exec(`DELETE FROM user_node_quality WHERE share_user_id=? AND node_id=?`, userID, nodeID)
	case userID > 0:
		res, err = a.db.db.Exec(`DELETE FROM user_node_quality WHERE share_user_id=?`, userID)
	case nodeID >= 0:
		res, err = a.db.db.Exec(`DELETE FROM user_node_quality WHERE node_id=?`, nodeID)
	default:
		res, err = a.db.db.Exec(`DELETE FROM user_node_quality`)
	}
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// ---------------------------------------------------------------------------
// Stream quality classifier (shared between Edge Agent & Master direct playback)

type streamQualityEvaluation struct {
	Status      string // "good", "bad", "stalled", or "" (inconclusive)
	Reason      string
	RTTMs       int
	RetransRate float64
	AvgBps      int64
}

func evaluateStreamQualitySample(
	startMetrics, endMetrics tcpStreamMetrics,
	hasTCPInfo bool,
	bytesSent int64,
	elapsed time.Duration,
	speedLimitMbps int,
	earlyCheck bool,
) streamQualityEvaluation {
	out := streamQualityEvaluation{RTTMs: -1}
	elapsedSec := elapsed.Seconds()
	if elapsedSec < 1.0 {
		return out
	}
	out.AvgBps = int64(float64(bytesSent*8) / elapsedSec)

	var retransDelta, segsDelta uint64
	var rwndRatio float64
	var deliveryBps int64
	if hasTCPInfo {
		out.RTTMs = endMetrics.RTTMs
		deliveryBps = endMetrics.DeliveryRateBps
		if endMetrics.TotalRetrans >= startMetrics.TotalRetrans {
			retransDelta = endMetrics.TotalRetrans - startMetrics.TotalRetrans
		}
		if endMetrics.DataSegsOut >= startMetrics.DataSegsOut {
			segsDelta = endMetrics.DataSegsOut - startMetrics.DataSegsOut
		}
		if segsDelta > 0 {
			out.RetransRate = float64(retransDelta) / float64(segsDelta)
			if out.RetransRate > 1.0 {
				out.RetransRate = 1.0
			}
		}
		var busyDelta, rwndDelta uint64
		if endMetrics.BusyTimeUs >= startMetrics.BusyTimeUs {
			busyDelta = endMetrics.BusyTimeUs - startMetrics.BusyTimeUs
		}
		if endMetrics.RwndLimitedUs >= startMetrics.RwndLimitedUs {
			rwndDelta = endMetrics.RwndLimitedUs - startMetrics.RwndLimitedUs
		}
		if busyDelta > 0 {
			rwndRatio = float64(rwndDelta) / float64(busyDelta)
		}
	}

	// If the user/site intentionally caps speed, multi-connection players split
	// the cap across parallel Range streams. Never blame the node for throughput
	// when a speed cap is active (still honor genuine TCP high retransmissions).
	rateCapped := speedLimitMbps > 0
	// If client's receive window is full (>= 55% rwnd_limited), playback buffer is saturated => silky smooth!
	playerBufferFull := hasTCPInfo && rwndRatio >= 0.55

	if earlyCheck {
		if elapsed < 6*time.Second || playerBufferFull {
			return out
		}
		if hasTCPInfo && retransDelta >= 20 && out.RetransRate >= 0.08 {
			out.Status = "stalled"
			out.Reason = fmt.Sprintf("起播高重传 %.1f%%", out.RetransRate*100)
			return out
		}
		if !rateCapped && hasTCPInfo && retransDelta >= 10 && out.RetransRate >= 0.04 && out.AvgBps < 2_500_000 {
			out.Status = "stalled"
			out.Reason = fmt.Sprintf("起播丢包限速 %.1f Mbps", float64(out.AvgBps)/1_000_000)
			return out
		}
		if !rateCapped && out.AvgBps < 1_200_000 && (!hasTCPInfo || (deliveryBps > 0 && deliveryBps < 2_000_000 && rwndRatio < 0.35)) {
			out.Status = "stalled"
			out.Reason = fmt.Sprintf("起播拉流极慢 %.1f Mbps", float64(out.AvgBps)/1_000_000)
			return out
		}
		return out
	}

	// Final end-of-stream evaluation.
	if elapsed < 3*time.Second && bytesSent < (2<<20) {
		return out
	}
	if hasTCPInfo && !playerBufferFull && retransDelta >= 15 && out.RetransRate >= 0.06 {
		out.Status = "bad"
		out.Reason = fmt.Sprintf("TCP 高重传 %.1f%%", out.RetransRate*100)
		return out
	}
	if !rateCapped && !playerBufferFull && elapsed >= 5*time.Second && out.AvgBps < 2_000_000 && (!hasTCPInfo || (deliveryBps > 0 && deliveryBps < 3_000_000 && rwndRatio < 0.40)) {
		out.Status = "bad"
		out.Reason = fmt.Sprintf("回程吞吐不足 %.1f Mbps", float64(out.AvgBps)/1_000_000)
		return out
	}
	if !rateCapped && !playerBufferFull && elapsed >= 4*time.Second && bytesSent < (512<<10) {
		out.Status = "stalled"
		out.Reason = "起播缓冲不足中断"
		return out
	}
	// Good sample: meaningful volume delivered cleanly with low retrans.
	lowRetrans := !hasTCPInfo || retransDelta < 10 || out.RetransRate < 0.025
	goodSpeed := out.AvgBps >= 8_000_000 || playerBufferFull || deliveryBps >= 12_000_000 || rateCapped
	if bytesSent >= (4<<20) && lowRetrans && goodSpeed {
		out.Status = "good"
		out.Reason = "播放流畅"
		return out
	}
	return out
}

// ---------------------------------------------------------------------------
// Request helpers for zero-byte rapid retry key extraction

func adaptiveDispatchMediaKey(r *http.Request) (mediaKey string, isStart bool) {
	if r == nil || r.URL == nil || r.Method != http.MethodGet {
		return "", false
	}
	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHdr == "" {
		isStart = true
	} else {
		low := strings.ToLower(rangeHdr)
		if strings.HasPrefix(low, "bytes=0-") {
			rest := strings.TrimSpace(strings.TrimPrefix(low, "bytes=0-"))
			if comma := strings.IndexByte(rest, ','); comma >= 0 {
				rest = strings.TrimSpace(rest[:comma])
			}
			if rest == "" {
				isStart = true
			} else if endVal, err := strconv.ParseInt(rest, 10, 64); err == nil && endVal >= adaptiveRetryMinRangeEnd {
				isStart = true
			}
		}
	}
	if !isStart {
		return "", false
	}
	p := strings.ToLower(strings.TrimSpace(r.URL.Path))
	if p == "" {
		return "", false
	}
	if len(p) > 256 {
		p = p[:256]
	}
	return p, true
}

// ---------------------------------------------------------------------------
// Admin API DTO & handler: GET / DELETE /api/isp-routes/adaptive-scores

type adaptiveScoreRowView struct {
	ShareUserID    int64   `json:"share_user_id"`
	Username       string  `json:"username"`
	ISPGroup       string  `json:"isp_group"`
	ISPLabel       string  `json:"isp_label"`
	NodeID         int64   `json:"node_id"`
	NodeName       string  `json:"node_name"`
	TimeBucket     string  `json:"time_bucket"`
	BucketLabel    string  `json:"bucket_label"`
	EffectiveScore float64 `json:"effective_score"`
	HealthTier     string  `json:"health_tier"` // "healthy" | "degraded" | "severe"
	AvgRTTMs       int     `json:"avg_rtt_ms"`
	RetransPercent float64 `json:"retrans_percent"`
	AvgMbps        float64 `json:"avg_mbps"`
	GoodSamples    int     `json:"good_samples"`
	BadSamples     int     `json:"bad_samples"`
	LastReason     string  `json:"last_reason"`
	LastEventAt    string  `json:"last_event_at"`
}

func (a *App) handleAdaptiveRouteScores(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if a.pm == nil || a.pm.edges == nil || a.pm.edges.adaptive == nil {
		a.jsonOK(w, map[string]any{
			"enabled":        false,
			"peak_start":     adaptiveDefaultPeakStart,
			"peak_end":       adaptiveDefaultPeakEnd,
			"current_bucket": adaptiveBucketOffpeak,
			"items":          []adaptiveScoreRowView{},
		})
		return
	}
	art := a.pm.edges.adaptive
	switch r.Method {
	case http.MethodGet:
		now := routeScheduleNow()
		enabled, pStart, pEnd, curBucket, _ := art.settingsSnapshot(now)

		// Snapshot user names and node names cleanly without holding art.mu.
		userNames := make(map[int64]string)
		if a.db != nil && a.db.db != nil {
			if rows, err := a.db.db.Query(`SELECT id, username FROM share_users`); err == nil {
				for rows.Next() {
					var uid int64
					var uname string
					if rows.Scan(&uid, &uname) == nil {
						userNames[uid] = uname
					}
				}
				rows.Close()
			}
		}
		nodeNames := make(map[int64]string)
		a.pm.edges.mu.RLock()
		nodeNames[0] = a.pm.edges.masterDisplayNameLocked()
		for nid, n := range a.pm.edges.nodes {
			if n != nil {
				nodeNames[nid] = n.name
			}
		}
		a.pm.edges.mu.RUnlock()

		art.mu.RLock()
		items := make([]adaptiveScoreRowView, 0, len(art.scores))
		for k, e := range art.scores {
			eff := effectiveAdaptiveScoreAt(e, now)
			tier := adaptiveHealthTier(eff)
			uname := userNames[k.userID]
			if uname == "" {
				uname = fmt.Sprintf("用户 #%d", k.userID)
			}
			nname := nodeNames[k.nodeID]
			if nname == "" {
				nname = fmt.Sprintf("节点 #%d", k.nodeID)
			}
			lastAt := ""
			if e.lastEventMS > 0 {
				lastAt = time.UnixMilli(e.lastEventMS).UTC().Format(time.RFC3339)
			}
			retransPct := 0.0
			if !math.IsNaN(e.retransRate) && !math.IsInf(e.retransRate, 0) && e.retransRate >= 0 {
				rr := e.retransRate
				if rr > 1.0 {
					rr = 1.0
				}
				retransPct = math.Round(rr*1000) / 10
			}
			items = append(items, adaptiveScoreRowView{
				ShareUserID:    k.userID,
				Username:       uname,
				ISPGroup:       k.ispGroup,
				ISPLabel:       ispGroupLabel(k.ispGroup),
				NodeID:         k.nodeID,
				NodeName:       nname,
				TimeBucket:     k.bucket,
				BucketLabel:    adaptiveBucketLabel(k.bucket),
				EffectiveScore: eff,
				HealthTier:     adaptiveHealthTierName(tier),
				AvgRTTMs:       e.avgRTTMs,
				RetransPercent: retransPct,
				AvgMbps:        roundMbps(e.avgBps),
				GoodSamples:    e.goodSamples,
				BadSamples:     e.badSamples,
				LastReason:     e.lastReason,
				LastEventAt:    lastAt,
			})
		}
		art.mu.RUnlock()

		// Sort: degraded/severe first, then most recent event first.
		sort.Slice(items, func(i, j int) bool {
			ti := adaptiveHealthTier(items[i].EffectiveScore)
			tj := adaptiveHealthTier(items[j].EffectiveScore)
			if ti != tj {
				return ti > tj
			}
			return items[i].LastEventAt > items[j].LastEventAt
		})
		if len(items) > 200 {
			items = items[:200]
		}
		a.jsonOK(w, map[string]any{
			"enabled":        enabled,
			"peak_start":     pStart,
			"peak_end":       pEnd,
			"current_bucket": curBucket,
			"bucket_label":   adaptiveBucketLabel(curBucket),
			"items":          items,
		})
	case http.MethodDelete:
		q := r.URL.Query()
		var userID int64
		if rawUser := strings.TrimSpace(q.Get("user_id")); rawUser != "" {
			parsed, err := strconv.ParseInt(rawUser, 10, 64)
			if err != nil || parsed <= 0 {
				a.jsonErr(w, http.StatusBadRequest, "无效的 user_id 参数")
				return
			}
			userID = parsed
		}
		nodeID := int64(-1)
		if rawNode := strings.TrimSpace(q.Get("node_id")); rawNode != "" {
			parsed, err := strconv.ParseInt(rawNode, 10, 64)
			if err != nil || parsed < 0 {
				a.jsonErr(w, http.StatusBadRequest, "无效的 node_id 参数")
				return
			}
			nodeID = parsed
		}
		deleted, err := art.clearScores(userID, nodeID)
		if err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "重置自适应选路记录失败")
			return
		}
		a.jsonOK(w, map[string]any{"deleted": deleted})
	default:
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
