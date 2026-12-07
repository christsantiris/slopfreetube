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

// Miner coordinates the concurrent anti-slop discovery pipeline.
type Miner struct {
	cfg   config.Config
	store *db.Store
}

// NewMiner constructs a pipeline runner backed by config and SQLite.
func NewMiner(cfg config.Config, store *db.Store) *Miner {
	return &Miner{cfg: cfg, store: store}
}

// RunStage1And2 executes Stage 1 (Track A + Track B concurrently in goroutines)
// followed by Stage 2 (batch YouTube metadata + hard filtering) and saves survivors to SQLite.
func (m *Miner) RunStage1And2(ctx context.Context, req MineRequest) (MineResult, error) {
	if req.Topic.Name == "" {
		return MineResult{}, fmt.Errorf("a topic is required to mine videos")
	}
	if !m.cfg.HasYouTubeKey() {
		return MineResult{}, fmt.Errorf("YOUTUBE_API_KEY is missing in .env")
	}

	runCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	ytSvc, err := NewYouTubeService(runCtx, m.cfg.YouTubeAPIKey)
	if err != nil {
		return MineResult{}, err
	}

	var (
		wg             sync.WaitGroup
		trackA         []Candidate
		trackB         []Candidate
		trackAModel    string
		trackAErr      error
		trackBErr      error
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

	survivors, stats := FilterAndRank(merged, videoMeta, channelMeta, hiddenIDs, req, time.Now().UTC())
	stats.TrackACount = len(trackA)
	stats.TrackBCount = len(trackB)
	stats.DiscoveryModelUsed = trackAModel
	stats.Warnings = warnings

	// Persist surviving Stage 2 videos into SQLite.
	saved := 0
	for _, v := range survivors {
		if err := m.store.UpsertVideo(runCtx, v); err != nil {
			log.Printf("UpsertVideo %q error: %v", v.ID, err)
			continue
		}
		saved++
	}
	stats.SavedCount = saved

	log.Printf("Mined %q: TrackA=%d TrackB=%d Unique=%d | Dropped(subs=%d short=%d farm=%d hidden=%d unavail=%d) -> Saved=%d",
		req.Topic.Name, stats.TrackACount, stats.TrackBCount, stats.UniqueCandidates,
		stats.DroppedOverSubs, stats.DroppedTooShort, stats.DroppedContentFarm,
		stats.DroppedHidden, stats.DroppedUnavailable, stats.SavedCount,
	)

	return MineResult{
		Videos: survivors,
		Stats:  stats,
	}, nil
}
