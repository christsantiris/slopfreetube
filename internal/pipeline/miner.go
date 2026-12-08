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
//   - Stage 1: Track A (Gemini + Google Search grounding) & Track B (YouTube outlier crawl) in parallel
//   - Stage 2: Batch YouTube metadata fetch & zero-token hard filters (max subs, Shorts, content farms, hidden)
//   - Stage 3: Gemini 4 Neon multimodal video/audio slop audit with structured JSON output
//
// Only human-verified videos are persisted to SQLite.
func (m *Miner) RunFullPipeline(ctx context.Context, req MineRequest) (MineResult, error) {
	if req.Topic.Name == "" {
		return MineResult{}, fmt.Errorf("a topic is required to mine videos")
	}
	if !m.cfg.HasYouTubeKey() {
		return MineResult{}, fmt.Errorf("YOUTUBE_API_KEY is missing in .env")
	}

	// Allow enough time for parallel Stage 1 discovery + Stage 3 multimodal video audits.
	runCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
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

	// Stage 1 — Track A (Gemini + Google Search Grounding) in parallel goroutine.
	if m.cfg.HasGeminiKey() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			trackA, trackAModel, trackAErr = DiscoverOffPlatform(runCtx, m.cfg.GeminiAPIKey, m.cfg.GeminiDiscoveryModel, req.Topic.Name)
			if trackAErr != nil {
				log.Printf("Stage 1 Track A warning for %q: %v", req.Topic.Name, trackAErr)
			}
		}()
	} else {
		trackAErr = fmt.Errorf("GEMINI_API_KEY not configured; skipped off-platform search")
	}

	// Stage 1 — Track B (YouTube Outlier Crawl) in parallel goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		trackB, trackBErr = DiscoverYouTubeOutliers(runCtx, ytSvc, req.Topic.Name)
		if trackBErr != nil {
			log.Printf("Stage 1 Track B warning for %q: %v", req.Topic.Name, trackBErr)
		}
	}()

	wg.Wait()

	var warnings []string
	if trackAErr != nil {
		warnings = append(warnings, "Track A (Gemini Search): "+trackAErr.Error())
	}
	if trackBErr != nil {
		warnings = append(warnings, "Track B (YouTube Search): "+trackBErr.Error())
	}

	merged := DeduplicateCandidates(trackA, trackB)
	if len(merged) == 0 {
		if trackAErr != nil && trackBErr != nil {
			return MineResult{}, fmt.Errorf("both discovery tracks failed — Track A: %v | Track B: %v", trackAErr, trackBErr)
		}
		return MineResult{
			Stats: MineStats{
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

	// Cap shortlist passed to Stage 3 at the configured quota-friendly batch size (default 10).
	if req.MaxResults <= 0 {
		req.MaxResults = m.cfg.AuditBatchSize
		if req.MaxResults <= 0 {
			req.MaxResults = 10
		}
	}

	shortlist, stats := FilterAndRank(merged, videoMeta, channelMeta, hiddenIDs, req, time.Now().UTC())
	stats.TrackACount = len(trackA)
	stats.TrackBCount = len(trackB)
	stats.Stage2Survivors = len(shortlist)
	stats.DiscoveryModelUsed = trackAModel
	stats.Warnings = warnings

	if len(shortlist) == 0 {
		return MineResult{Stats: stats}, nil
	}

	// Stage 3 — Multimodal Slop Audit (Gemini 4 Neon).
	// Reuse any existing verified Stage 3 verdicts already cached in SQLite to save tokens.
	var (
		toAudit  []db.Video
		verified []db.Video
	)
	for _, v := range shortlist {
		existing, err := m.store.GetVideo(runCtx, v.ID)
		if err == nil && !existing.IsMock && existing.AuthenticityScore > 0 {
			v.AuthenticityScore = existing.AuthenticityScore
			v.AuthenticityNote = existing.AuthenticityNote
			v.RedFlags = existing.RedFlags
			verified = append(verified, v)
			stats.AuditCachedCount++
			continue
		}
		toAudit = append(toAudit, v)
	}

	if len(toAudit) > 0 {
		if !m.cfg.HasGeminiKey() {
			stats.Warnings = append(stats.Warnings, "Stage 3 skipped: GEMINI_API_KEY is missing in .env")
		} else {
			audited, auditStats, auditErr := AuditShortlist(runCtx, m.cfg.GeminiAPIKey, m.cfg.GeminiAuditModel, toAudit, 4)
			if auditErr != nil {
				return MineResult{}, fmt.Errorf("stage 3 multimodal audit: %w", auditErr)
			}
			stats.AuditedCount = auditStats.AuditedCount
			stats.DroppedAISlop = auditStats.DroppedAISlop
			stats.AuditFailed = auditStats.AuditFailed
			stats.AuditModelUsed = auditStats.ModelUsed
			stats.Warnings = append(stats.Warnings, auditStats.Warnings...)

			// Delete any previously stored videos that failed Stage 3 audit.
			passedIDs := make(map[string]bool, len(audited))
			for _, v := range audited {
				passedIDs[v.ID] = true
			}
			for _, candidate := range toAudit {
				if !passedIDs[candidate.ID] {
					_ = m.store.DeleteVideo(runCtx, candidate.ID)
				}
			}

			verified = append(verified, audited...)
		}
	}

	// Persist verified human-made videos into SQLite.
	saved := 0
	for _, v := range verified {
		if err := m.store.UpsertVideo(runCtx, v); err != nil {
			log.Printf("UpsertVideo %q error: %v", v.ID, err)
			continue
		}
		saved++
	}
	stats.SavedCount = saved

	log.Printf("Mined %q: TrackA=%d TrackB=%d Unique=%d | Stage2Dropped(subs=%d short=%d farm=%d hidden=%d unavail=%d) -> Shortlist=%d | Stage3(audited=%d cached=%d slop=%d failed=%d model=%s) -> Saved=%d",
		req.Topic.Name, stats.TrackACount, stats.TrackBCount, stats.UniqueCandidates,
		stats.DroppedOverSubs, stats.DroppedTooShort, stats.DroppedContentFarm,
		stats.DroppedHidden, stats.DroppedUnavailable, stats.Stage2Survivors,
		stats.AuditedCount, stats.AuditCachedCount, stats.DroppedAISlop, stats.AuditFailed, stats.AuditModelUsed,
		stats.SavedCount,
	)

	return MineResult{
		Videos: verified,
		Stats:  stats,
	}, nil
}
