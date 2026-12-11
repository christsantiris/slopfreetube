package pipeline

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"google.golang.org/api/youtube/v3"

	"slopfreetube/internal/config"
	"slopfreetube/internal/db"
)

const maxDiscoveryRounds = 3

// Miner coordinates discovery, hard filters, and the multimodal audit.
type Miner struct {
	cfg   config.Config
	store *db.Store

	newYouTubeService   func(context.Context, string) (*youtube.Service, error)
	discoverOffPlatform func(context.Context, string, string, string) ([]Candidate, string, error)
	auditShortlist      func(context.Context, string, string, string, []db.Video, int, func(db.Video)) ([]db.Video, AuditBatchStats, error)
}

func NewMiner(cfg config.Config, store *db.Store) *Miner {
	return &Miner{
		cfg: cfg, store: store,
		newYouTubeService: NewYouTubeService, discoverOffPlatform: DiscoverOffPlatform,
		auditShortlist: AuditShortlistWithProgress,
	}
}

// RunFullPipeline works toward MaxResults verified videos, replacing rejected
// candidates and paging through search results as needed. Work is bounded by
// three search pages per query, three audit attempts per requested result, and
// a two-minute deadline. Only audited, on-topic videos are saved.
func (m *Miner) RunFullPipeline(ctx context.Context, req MineRequest) (MineResult, error) {
	if req.Topic.Name == "" {
		return MineResult{}, fmt.Errorf("a topic is required to mine videos")
	}
	if !m.cfg.HasYouTubeKey() {
		return MineResult{}, fmt.Errorf("YOUTUBE_API_KEY is missing in .env")
	}
	if req.MaxResults <= 0 {
		req.MaxResults = m.cfg.AuditBatchSize
		if req.MaxResults <= 0 {
			req.MaxResults = 10
		}
	}

	emit := func(phase string, count int, video *db.Video) {
		if req.OnProgress != nil {
			req.OnProgress(MineProgress{Phase: phase, SavedCount: count, TargetResults: req.MaxResults, Video: video})
		}
	}
	emit("discovery", 0, nil)
	runCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	ytSvc, err := m.newYouTubeService(runCtx, m.cfg.YouTubeAPIKey)
	if err != nil {
		return MineResult{}, err
	}
	hiddenIDs, err := m.store.HiddenChannelIDs(runCtx)
	if err != nil {
		return MineResult{}, fmt.Errorf("load hidden channels: %w", err)
	}
	knownIDs, err := m.store.KnownVideoIDs(runCtx)
	if err != nil {
		return MineResult{}, fmt.Errorf("load known video ids: %w", err)
	}

	discovery := newYouTubeDiscovery(ytSvc, req.Topic.Name, req.Topic.MinePass)
	var trackA, trackB []Candidate
	var trackAModel string
	var trackAErr, trackBErr error
	var wg sync.WaitGroup
	if m.cfg.HasGeminiKey() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			trackA, trackAModel, trackAErr = m.discoverOffPlatform(runCtx, m.cfg.GeminiAPIKey, m.cfg.GeminiDiscoveryModel, req.Topic.Name)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		trackB, trackBErr = discovery.Next(runCtx)
	}()
	wg.Wait()

	if len(trackA)+len(trackB) == 0 && trackAErr != nil && trackBErr != nil {
		return MineResult{}, fmt.Errorf("both discovery tracks failed — Track A: %v | Track B: %v", trackAErr, trackBErr)
	}
	if req.Topic.ID > 0 && (trackBErr == nil || len(trackA)+len(trackB) > 0) {
		if err := m.store.IncrementTopicMinePass(runCtx, req.Topic.ID); err != nil {
			log.Printf("advance mining pass: %v", err)
		}
	}

	stats := MineStats{
		MinePass: req.Topic.MinePass, TrackACount: len(trackA), TrackBCount: len(trackB),
		DiscoveryModelUsed: trackAModel, SearchRounds: 1,
		TargetResults: req.MaxResults, AuditLimit: req.MaxResults * 3,
	}
	if trackAErr != nil && len(trackB) == 0 {
		stats.Warnings = append(stats.Warnings, "Track A (Gemini Search): "+trackAErr.Error())
	}
	if trackBErr != nil {
		stats.Warnings = append(stats.Warnings, "Track B (YouTube Search): "+trackBErr.Error())
	}

	candidates := DeduplicateCandidates(trackA, trackB)
	seen := make(map[string]bool)
	var pending, verified []db.Video
	attempted := 0
	persisted := make(map[string]bool)
	persistVerified := func(v db.Video) {
		if persisted[v.ID] {
			return
		}
		// Save before notifying the browser, including results completed just as
		// the request deadline expires. A disconnect cannot discard these videos.
		saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(runCtx), 5*time.Second)
		defer saveCancel()
		if err := m.store.UpsertVideo(saveCtx, v); err != nil {
			stats.Warnings = append(stats.Warnings, "Could not save a verified video: "+err.Error())
			return
		}
		persisted[v.ID] = true
		verified = append(verified, v)
		stats.SavedCount++
		emit("auditing", stats.SavedCount, &v)
	}
	for {
		if runCtx.Err() != nil {
			stats.StopReason = "Search time limit reached. Verified results were kept; mine again to continue."
			break
		}

		// Filter every fresh discovery, retaining the entire ranked queue so failed
		// audits do not discard otherwise eligible replacement candidates.
		if len(candidates) > 0 {
			emit("filtering", stats.SavedCount, nil)
			var fresh []Candidate
			var ids []string
			for _, c := range candidates {
				if seen[c.VideoID] {
					continue
				}
				seen[c.VideoID] = true
				fresh = append(fresh, c)
				if !knownIDs[c.VideoID] {
					ids = append(ids, c.VideoID)
				}
			}
			videoMeta, channelMeta, err := FetchVideoAndChannelMetadata(runCtx, ytSvc, ids)
			if err != nil {
				stats.Warnings = append(stats.Warnings, "Stage 2 metadata fetch: "+err.Error())
				stats.StopReason = "Metadata lookup failed. Verified results were kept."
				break
			}
			filterReq := req
			filterReq.MaxResults = len(fresh)
			shortlist, filtered := FilterAndRank(fresh, videoMeta, channelMeta, hiddenIDs, knownIDs, filterReq, time.Now().UTC())
			stats.UniqueCandidates += filtered.UniqueCandidates
			stats.DroppedAlreadySeen += filtered.DroppedAlreadySeen
			stats.DroppedOverSubs += filtered.DroppedOverSubs
			stats.DroppedTooShort += filtered.DroppedTooShort
			stats.DroppedContentFarm += filtered.DroppedContentFarm
			stats.DroppedHidden += filtered.DroppedHidden
			stats.DroppedUnavailable += filtered.DroppedUnavailable
			stats.Stage2Survivors += len(shortlist)
			pending = append(pending, shortlist...)
			candidates = nil
		}

		if !m.cfg.HasGeminiKey() {
			stats.StopReason = "Stage 3 skipped: GEMINI_API_KEY is missing in .env."
			break
		}
		if len(verified) >= req.MaxResults {
			stats.StopReason = "Verified result target reached."
			break
		}
		if attempted >= stats.AuditLimit {
			stats.StopReason = "Audit limit reached. Mine again to continue looking for verified results."
			break
		}
		if len(pending) == 0 {
			if discovery.exhausted() || stats.SearchRounds >= maxDiscoveryRounds {
				stats.StopReason = "Search window finished. Mine again to explore another window."
				break
			}
			var searchErr error
			emit("discovery", stats.SavedCount, nil)
			candidates, searchErr = discovery.Next(runCtx)
			stats.SearchRounds++
			stats.TrackBCount += len(candidates)
			if searchErr != nil {
				stats.Warnings = append(stats.Warnings, "Track B (YouTube Search): "+searchErr.Error())
			}
			continue
		}

		batchSize := min(req.MaxResults-len(verified), len(pending), stats.AuditLimit-attempted)
		batch := pending[:batchSize]
		pending = pending[batchSize:]
		attempted += batchSize
		auditModel := m.cfg.GeminiAuditModel
		if stats.AuditModelUsed != "" {
			auditModel = stats.AuditModelUsed
		}
		emit("auditing", stats.SavedCount, nil)
		passed, audited, auditErr := m.auditShortlist(runCtx, m.cfg.GeminiAPIKey, auditModel, req.Topic.Name, batch, 4, persistVerified)
		stats.AuditedCount += audited.AuditedCount
		stats.DroppedAISlop += audited.DroppedAISlop
		stats.DroppedOffTopic += audited.DroppedOffTopic
		stats.AuditFailed += audited.AuditFailed
		if audited.ModelUsed != "" {
			stats.AuditModelUsed = audited.ModelUsed
		}
		for _, warning := range audited.Warnings {
			if len(stats.Warnings) < 6 {
				stats.Warnings = append(stats.Warnings, warning)
			}
		}

		// A canceled request must not erase work already completed by other audit
		// workers. Use a short independent context only to save those results.
		saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(runCtx), 5*time.Second)
		for vid, reason := range audited.RejectedReasons {
			if err := m.store.RecordRejectedVideo(saveCtx, vid, reason); err != nil {
				log.Printf("record rejected video %s: %v", vid, err)
			}
		}
		for _, v := range passed {
			// Deduplicates callbacks and supports audit implementations that return
			// completed results without emitting individual notifications.
			persistVerified(v)
		}
		saveCancel()
		if auditErr != nil {
			stats.Warnings = append(stats.Warnings, "Stage 3 audit: "+auditErr.Error())
			stats.StopReason = "Video auditing failed. Verified results were kept."
			break
		}
		if audited.AuditFailed > 0 && audited.AuditedCount == 0 {
			stats.StopReason = "Video audits failed. Check the API errors below before mining again."
			break
		}
	}
	stats.SearchRequests = discovery.requests
	log.Printf("Mined %q: searched=%d candidates=%d eligible=%d audited=%d failed=%d saved=%d/%d: %s",
		req.Topic.Name, stats.SearchRequests, stats.UniqueCandidates, stats.Stage2Survivors,
		stats.AuditedCount, stats.AuditFailed, stats.SavedCount, stats.TargetResults, stats.StopReason)
	return MineResult{Videos: verified, Stats: stats}, nil
}
