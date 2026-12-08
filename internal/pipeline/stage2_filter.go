package pipeline

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"slopfreetube/internal/db"
)

var isoDurationRegex = regexp.MustCompile(`^P(?:(\d+)D)?T?(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?$`)

// ParseISO8601Duration converts a YouTube ISO-8601 duration (e.g. "PT14M32S") into seconds.
func ParseISO8601Duration(iso string) int {
	m := isoDurationRegex.FindStringSubmatch(strings.TrimSpace(iso))
	if len(m) == 0 {
		return 0
	}
	parse := func(s string) int {
		if s == "" {
			return 0
		}
		n, _ := strconv.Atoi(s)
		return n
	}
	days := parse(m[1])
	hours := parse(m[2])
	mins := parse(m[3])
	secs := parse(m[4])
	return days*86400 + hours*3600 + mins*60 + secs
}

// IsLikelyContentFarm flags channels uploading at an unsustainable factory pace
// (e.g., uploading nearly every single day over weeks/months).
func IsLikelyContentFarm(channelPublishedAt time.Time, totalVideos uint64, now time.Time) bool {
	if channelPublishedAt.IsZero() || totalVideos < 25 {
		return false
	}
	daysActive := now.Sub(channelPublishedAt).Hours() / 24.0
	if daysActive < 14 {
		return true
	}
	uploadsPerDay := float64(totalVideos) / daysActive
	return uploadsPerDay >= 0.85
}

// IsShortTagged reports whether the title or tags mark a video as a YouTube Short.
func IsShortTagged(title string, tags []string) bool {
	lowerTitle := strings.ToLower(title)
	if strings.Contains(lowerTitle, "#shorts") || strings.Contains(lowerTitle, "#short") {
		return true
	}
	for _, tag := range tags {
		lt := strings.ToLower(strings.TrimSpace(tag))
		if lt == "shorts" || lt == "#shorts" || lt == "youtubeshorts" {
			return true
		}
	}
	return false
}

// ComputeOutlierScore scores indie creator videos with strong human engagement
// (like-to-view and comment-to-view ratios) while dampening tiny spammy <250-view uploads.
func ComputeOutlierScore(views, likes, comments uint64, subs int) float64 {
	if views == 0 {
		return 0
	}

	likeRatio := float64(likes) / float64(views)
	commentRatio := float64(comments) / float64(views)

	// Cap extreme outlier ratios on tiny-view videos so a 20-view video with 5 likes doesn't beat real indie creators.
	if likeRatio > 0.20 {
		likeRatio = 0.20
	}
	if commentRatio > 0.05 {
		commentRatio = 0.05
	}

	// Comments are weighted heavily because real audience discussion is a strong human signal.
	engagement := likeRatio + (commentRatio * 4.0)

	// Require meaningful view traction (>= 250 views) for full confidence.
	confidence := 1.0
	if views < 250 {
		confidence = float64(views) / 250.0 * 0.5
	} else {
		confidence = 1.0 + math.Min(0.8, math.Log10(float64(views)/250.0)*0.25)
	}

	// Mild indie-creator lift for established small channels (500–50K subs), avoiding boost for 0–100 sub throwaway slop accounts.
	sizeBonus := 1.0
	if subs >= 500 && subs <= 50000 {
		sizeBonus = 1.25
	} else if subs < 100 {
		sizeBonus = 0.65
	}

	return engagement * confidence * sizeBonus
}

// DeduplicateCandidates merges Track A and Track B candidates by VideoID.
// Track A (off-platform community picks) takes precedence over Track B when both find the same video.
func DeduplicateCandidates(trackA, trackB []Candidate) []Candidate {
	seen := make(map[string]bool, len(trackA)+len(trackB))
	var merged []Candidate

	for _, c := range trackA {
		if c.VideoID == "" || seen[c.VideoID] {
			continue
		}
		seen[c.VideoID] = true
		merged = append(merged, c)
	}
	for _, c := range trackB {
		if c.VideoID == "" || seen[c.VideoID] {
			continue
		}
		seen[c.VideoID] = true
		merged = append(merged, c)
	}
	return merged
}

// FilterAndRank runs Stage 2 hard metadata filtering (zero LLM token cost), skips already-seen
// videos BEFORE truncating to MaxResults, and ranks fresh survivors for Stage 3 auditing.
func FilterAndRank(
	candidates []Candidate,
	videoMeta map[string]VideoMeta,
	channelMeta map[string]ChannelMeta,
	hiddenChannelIDs map[string]bool,
	knownVideoIDs map[string]bool,
	req MineRequest,
	now time.Time,
) ([]db.Video, MineStats) {
	stats := MineStats{
		UniqueCandidates: len(candidates),
	}

	type scoredVideo struct {
		video db.Video
		score float64
	}

	var survivors []scoredVideo

	for _, cand := range candidates {
		if knownVideoIDs[cand.VideoID] {
			stats.DroppedAlreadySeen++
			continue
		}

		vm, ok := videoMeta[cand.VideoID]
		if !ok || !vm.Embeddable {
			stats.DroppedUnavailable++
			continue
		}

		if hiddenChannelIDs[vm.ChannelID] {
			stats.DroppedHidden++
			continue
		}

		cm, hasChan := channelMeta[vm.ChannelID]
		subs := 0
		if hasChan {
			subs = cm.SubscriberCount
		}

		if req.MaxSubs > 0 && subs > req.MaxSubs {
			stats.DroppedOverSubs++
			continue
		}

		if vm.DurationSeconds < req.MinDurationSeconds || IsShortTagged(vm.Title, vm.Tags) {
			stats.DroppedTooShort++
			continue
		}

		if hasChan && IsLikelyContentFarm(cm.PublishedAt, cm.VideoCount, now) {
			stats.DroppedContentFarm++
			continue
		}

		score := ComputeOutlierScore(vm.ViewCount, vm.LikeCount, vm.CommentCount, subs)
		if cand.DiscoverySource != "outlier" {
			score += 1.0
		}

		badge := cand.DiscoveryBadge
		if cand.DiscoverySource == "outlier" && subs > 25000 {
			badge = "Indie creator"
		}

		survivors = append(survivors, scoredVideo{
			score: score,
			video: db.Video{
				ID:                vm.ID,
				TopicID:           req.Topic.ID,
				TopicName:         req.Topic.Name,
				Title:             vm.Title,
				ChannelID:         vm.ChannelID,
				ChannelName:       vm.ChannelName,
				SubscriberCount:   subs,
				DurationSeconds:   vm.DurationSeconds,
				ThumbnailURL:      vm.ThumbnailURL,
				DiscoverySource:   cand.DiscoverySource,
				DiscoveryBadge:    badge,
				AuthenticityScore: 0, // Populated in Stage 3
				AuthenticityNote:  buildStage2Note(cand, vm),
				PublishedAt:       vm.PublishedAt,
				IsMock:            false,
			},
		})
	}

	sort.Slice(survivors, func(i, j int) bool {
		return survivors[i].score > survivors[j].score
	})

	limit := req.MaxResults
	if limit <= 0 {
		limit = 10
	}
	if len(survivors) > limit {
		survivors = survivors[:limit]
	}

	out := make([]db.Video, 0, len(survivors))
	for _, s := range survivors {
		out = append(out, s.video)
	}
	return out, stats
}

func buildStage2Note(cand Candidate, vm VideoMeta) string {
	if cand.ContextNote != "" {
		return fmt.Sprintf("Stage 2 verified (%s).", cand.ContextNote)
	}
	if vm.ViewCount > 0 {
		likePct := (float64(vm.LikeCount) / float64(vm.ViewCount)) * 100.0
		return fmt.Sprintf("Stage 2 verified (%.1f%% like ratio, %d comments).", likePct, vm.CommentCount)
	}
	return "Stage 2 metadata verified."
}
