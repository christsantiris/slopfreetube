package pipeline

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"slopfreetube/internal/config"
	"slopfreetube/internal/db"
)

// Miner coordinates the full 3-stage anti-slop pipeline.
type Miner struct {
	cfg   config.Config
	store *db.Store
}

// NewMiner constructs a pipeline runner backed by config and SQLite.
func NewMiner(cfg config.Config, store *db.Store) *Miner {
	return &Miner{cfg: cfg, store: store}
}

// RunFullPipeline executes:
//   - Stage 1: Track A (Gemini + Google Search grounding) & Track B (rotating YouTube discovery) in parallel
//   - Stage 2: Batch YouTube metadata fetch & zero-token hard filters (skipping already-seen & rejected videos first)
//   - Stage 3: Gemini multimodal video/audio audit (checking both topic relevance AND AI/stock slop)
//
// Only human-verified, on-topic videos are persisted to SQLite. Every click advances the topic's
// rotating mine pass so repeated clicks keep expanding your feed with brand-new creators.
func (m *Miner) RunFullPipeline(ctx context.Context, req MineRequest) (MineResult, error) {
	if req.Topic.Name == "" {
		return MineResult{}, fmt.Errorf("a topic is required to mine videos")
	}
	if !m.cfg.HasYouTubeKey() {
		return MineResult{}, fmt.Errorf("YOUTUBE_API_KEY is missing in .env")
	}

	runCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	ytSvc, err := NewYouTubeService(runCtx, m.cfg.YouTubeAPIKey)
	if err != nil {
		return MineResult{}, err
	}

	var (
		wg          sync.WaitGroup
		trackA      []Candidate
		trackB      []Candidate
		trackAModel string
		trackAErr   error
		trackBErr   error
	)

	// Stage 1 — Track A (Gemini + Google Search Grounding) as an optional parallel bonus.
	if m.cfg.HasGeminiKey() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			trackA, trackAModel, trackAErr = DiscoverOffPlatform(runCtx, m.cfg.GeminiAPIKey, m.cfg.GeminiDiscoveryModel, req.Topic.Name)
			if trackAErr != nil {
				log.Printf("Stage 1 Track A note for %q: %v", req.Topic.Name, trackAErr)
			}
		}()
	}

	// Stage 1 — Track B (Rotating, topic-natural YouTube discovery) in parallel goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		trackB, trackBErr = DiscoverYouTubeOutliers(runCtx, ytSvc, req.Topic.Name, req.Topic.MinePass)
		if trackBErr != nil {
			log.Printf("Stage 1 Track B warning for %q (pass %d): %v", req.Topic.Name, req.Topic.MinePass, trackBErr)
		}
	}()

	wg.Wait()

	// Advance rotating pass for the next click of "Mine New Videos" on this topic.
	if req.Topic.ID > 0 {
		_ = m.store.IncrementTopicMinePass(runCtx, req.Topic.ID)
	}

	var warnings []string
	// Only surface Track A warnings if Track B also found nothing (keeps UI clean on Free Tier when Search grounding is 429).
	if trackBErr != nil {
		warnings = append(warnings, "Track B (YouTube Search): "+trackBErr.Error())
	}
	if trackAErr != nil && len(trackB) == 0 {
		warnings = append(warnings, "Track A (Gemini Search): "+trackAErr.Error())
	}

	merged := DeduplicateCandidates(trackA, trackB)
	if len(merged) == 0 {
		if trackAErr != nil && trackBErr != nil {
			return MineResult{}, fmt.Errorf("both discovery tracks failed — Track A: %v | Track B: %v", trackAErr, trackBErr)
		}
		return MineResult{
			Stats: MineStats{
				MinePass:           req.Topic.MinePass,
				TrackACount:        len(trackA),
				TrackBCount:        len(trackB),
				DiscoveryModelUsed: trackAModel,
				Warnings:           warnings,
			},
		}, nil
	}

	// Stage 2 — Fetch batch metadata via YouTube Data API v3 (zero LLM tokens).
	ids := make([]string, 0, len(merged))
	for _, c := range merged {
		ids = append(ids, c.VideoID)
	}

	videoMeta, channelMeta, err := FetchVideoAndChannelMetadata(runCtx, ytSvc, ids)
	if err != nil {
		return MineResult{}, fmt.Errorf("stage 2 metadata fetch: %w", err)
	}

	hiddenIDs, err := m.store.HiddenChannelIDs(runCtx)
	if err != nil {
		return MineResult{}, fmt.Errorf("load hidden channels: %w", err)
	}

	knownIDs, err := m.store.KnownVideoIDs(runCtx)
	if err != nil {
		return MineResult{}, fmt.Errorf("load known video ids: %w", err)
	}

	if req.MaxResults <= 0 {
		req.MaxResults = m.cfg.AuditBatchSize
		if req.MaxResults <= 0 {
			req.MaxResults = 10
		}
	}

	shortlist, stats := FilterAndRank(merged, videoMeta, channelMeta, hiddenIDs, knownIDs, req, time.Now().UTC())
	stats.MinePass = req.Topic.MinePass
	stats.TrackACount = len(trackA)
	stats.TrackBCount = len(trackB)
	stats.Stage2Survivors = len(shortlist)
	stats.DiscoveryModelUsed = trackAModel
	stats.Warnings = warnings

	if len(shortlist) == 0 {
		return MineResult{Stats: stats}, nil
	}

	// Stage 3 — Multimodal Slop & Relevance Audit on fresh unseen shortlist.
	if !m.cfg.HasGeminiKey() {
		stats.Warnings = append(stats.Warnings, "Stage 3 skipped: GEMINI_API_KEY is missing in .env")
		return MineResult{Stats: stats}, nil
	}

	verified, auditStats, auditErr := AuditShortlist(runCtx, m.cfg.GeminiAPIKey, m.cfg.GeminiAuditModel, req.Topic.Name, shortlist, 4)
	if auditErr != nil {
		return MineResult{}, fmt.Errorf("stage 3 multimodal audit: %w", auditErr)
	}

	stats.AuditedCount = auditStats.AuditedCount
	stats.DroppedAISlop = auditStats.DroppedAISlop
	stats.DroppedOffTopic = auditStats.DroppedOffTopic
	stats.AuditFailed = auditStats.AuditFailed
	stats.AuditModelUsed = auditStats.ModelUsed
	stats.Warnings = append(stats.Warnings, auditStats.Warnings...)

	// Record rejected slop/off-topic video IDs so future clicks skip them instantly.
	for vid, reason := range auditStats.RejectedReasons {
		_ = m.store.RecordRejectedVideo(runCtx, vid, reason)
		_ = m.store.DeleteVideo(runCtx, vid)
	}

	// Persist verified human-made, on-topic videos into SQLite.
	saved := 0
	for _, v := range verified {
		if err := m.store.UpsertVideo(runCtx, v); err != nil {
			log.Printf("UpsertVideo %q error: %v", v.ID, err)
			continue
		}
		saved++
	}
	stats.SavedCount = saved

	log.Printf("Mined %q (pass #%d): TrackA=%d TrackB=%d Unique=%d | Stage2Dropped(seen=%d subs=%d short=%d farm=%d hidden=%d unavail=%d) -> Shortlist=%d | Stage3(audited=%d slop=%d offtopic=%d failed=%d model=%s) -> Saved=%d",
		req.Topic.Name, stats.MinePass+1, stats.TrackACount, stats.TrackBCount, stats.UniqueCandidates,
		stats.DroppedAlreadySeen, stats.DroppedOverSubs, stats.DroppedTooShort, stats.DroppedContentFarm,
		stats.DroppedHidden, stats.DroppedUnavailable, stats.Stage2Survivors,
		stats.AuditedCount, stats.DroppedAISlop, stats.DroppedOffTopic, stats.AuditFailed, stats.AuditModelUsed,
		stats.SavedCount,
	)

	return MineResult{
		Videos: verified,
		Stats:  stats,
	}, nil
}
