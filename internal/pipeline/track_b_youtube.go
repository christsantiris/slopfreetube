package pipeline

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/api/youtube/v3"
)

// VideoMeta holds normalized Stage 2 metadata fetched from YouTube videos.list.
type VideoMeta struct {
	ID              string
	Title           string
	ChannelID       string
	ChannelName     string
	DurationSeconds int
	ThumbnailURL    string
	PublishedAt     string
	ViewCount       uint64
	LikeCount       uint64
	CommentCount    uint64
	Embeddable      bool
	Tags            []string
}

// ChannelMeta holds normalized Stage 2 metadata fetched from YouTube channels.list.
type ChannelMeta struct {
	ID                    string
	Title                 string
	SubscriberCount       int
	HiddenSubscriberCount bool
	VideoCount            uint64
	PublishedAt           time.Time
}

// NewYouTubeService creates an authenticated YouTube Data API v3 client using an API key.
func NewYouTubeService(ctx context.Context, apiKey string) (*youtube.Service, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("YOUTUBE_API_KEY is not configured")
	}
	return youtube.NewService(ctx, option.WithAPIKey(apiKey))
}

// DiscoverYouTubeOutliers runs Stage 1 Track B:
// Executes two long-tail YouTube searches sorted by upload date (medium + long durations
// to bypass Shorts) to surface fresh small-channel candidates for Stage 2 outlier scoring.
func DiscoverYouTubeOutliers(ctx context.Context, svc *youtube.Service, topic string) ([]Candidate, error) {
	type searchSpec struct {
		query          string
		duration       string
		maxResults     int64
		publishedAfter time.Time
	}

	now := time.Now().UTC()
	specs := []searchSpec{
		{
			query:          fmt.Sprintf("%s deep dive OR build OR tutorial OR walkthrough", topic),
			duration:       "medium", // 4 to 20 minutes (skips Shorts)
			maxResults:     20,
			publishedAfter: now.AddDate(0, -4, 0),
		},
		{
			query:          fmt.Sprintf("%s workshop OR essay OR breakdown OR documentary", topic),
			duration:       "long", // > 20 minutes (skips Shorts)
			maxResults:     15,
			publishedAfter: now.AddDate(0, -6, 0),
		},
	}

	var (
		mu         sync.Mutex
		wg         sync.WaitGroup
		seen       = make(map[string]bool)
		candidates []Candidate
		errs       []error
	)

	for _, spec := range specs {
		wg.Add(1)
		go func(sp searchSpec) {
			defer wg.Done()

			call := svc.Search.List([]string{"id"}).
				Q(sp.query).
				Type("video").
				Order("date").
				VideoDuration(sp.duration).
				VideoEmbeddable("true").
				PublishedAfter(sp.publishedAfter.Format(time.RFC3339)).
				MaxResults(sp.maxResults).
				Context(ctx)

			resp, err := call.Do()
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}

			mu.Lock()
			defer mu.Unlock()
			for _, item := range resp.Items {
				if item.Id == nil || item.Id.VideoId == "" {
					continue
				}
				vid := item.Id.VideoId
				if seen[vid] {
					continue
				}
				seen[vid] = true
				candidates = append(candidates, Candidate{
					VideoID:         vid,
					DiscoverySource: "outlier",
					DiscoveryBadge:  "Small-channel outlier",
				})
			}
		}(spec)
	}

	wg.Wait()

	if len(candidates) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("youtube search failed: %w", errs[0])
	}
	return candidates, nil
}

// FetchVideoAndChannelMetadata batches videos.list and channels.list calls (50 IDs per request)
// to minimize YouTube API quota usage (1 unit per 50 items).
func FetchVideoAndChannelMetadata(ctx context.Context, svc *youtube.Service, videoIDs []string) (map[string]VideoMeta, map[string]ChannelMeta, error) {
	videos := make(map[string]VideoMeta, len(videoIDs))
	channelIDSet := make(map[string]bool)
	var channelIDs []string

	// Fetch videos in batches of 50.
	for start := 0; start < len(videoIDs); start += 50 {
		end := start + 50
		if end > len(videoIDs) {
			end = len(videoIDs)
		}
		batch := videoIDs[start:end]

		resp, err := svc.Videos.List([]string{"snippet", "contentDetails", "statistics", "status"}).
			Id(batch...).
			Context(ctx).
			Do()
		if err != nil {
			return nil, nil, fmt.Errorf("youtube videos.list batch: %w", err)
		}

		for _, item := range resp.Items {
			if item == nil || item.Snippet == nil || item.ContentDetails == nil {
				continue
			}

			meta := VideoMeta{
				ID:              item.Id,
				Title:           item.Snippet.Title,
				ChannelID:       item.Snippet.ChannelId,
				ChannelName:     item.Snippet.ChannelTitle,
				DurationSeconds: ParseISO8601Duration(item.ContentDetails.Duration),
				ThumbnailURL:    bestThumbnailURL(item.Id, item.Snippet.Thumbnails),
				PublishedAt:     item.Snippet.PublishedAt,
				Embeddable:      item.Status == nil || item.Status.Embeddable,
				Tags:            item.Snippet.Tags,
			}
			if item.Statistics != nil {
				meta.ViewCount = item.Statistics.ViewCount
				meta.LikeCount = item.Statistics.LikeCount
				meta.CommentCount = item.Statistics.CommentCount
			}
			videos[item.Id] = meta

			if meta.ChannelID != "" && !channelIDSet[meta.ChannelID] {
				channelIDSet[meta.ChannelID] = true
				channelIDs = append(channelIDs, meta.ChannelID)
			}
		}
	}

	// Fetch unique channels in batches of 50.
	channels := make(map[string]ChannelMeta, len(channelIDs))
	for start := 0; start < len(channelIDs); start += 50 {
		end := start + 50
		if end > len(channelIDs) {
			end = len(channelIDs)
		}
		batch := channelIDs[start:end]

		resp, err := svc.Channels.List([]string{"snippet", "statistics"}).
			Id(batch...).
			Context(ctx).
			Do()
		if err != nil {
			return nil, nil, fmt.Errorf("youtube channels.list batch: %w", err)
		}

		for _, item := range resp.Items {
			if item == nil {
				continue
			}
			cm := ChannelMeta{ID: item.Id}
			if item.Snippet != nil {
				cm.Title = item.Snippet.Title
				if t, err := time.Parse(time.RFC3339, item.Snippet.PublishedAt); err == nil {
					cm.PublishedAt = t
				}
			}
			if item.Statistics != nil {
				cm.SubscriberCount = int(item.Statistics.SubscriberCount)
				cm.HiddenSubscriberCount = item.Statistics.HiddenSubscriberCount
				cm.VideoCount = item.Statistics.VideoCount
			}
			channels[item.Id] = cm
		}
	}

	return videos, channels, nil
}

func bestThumbnailURL(videoID string, thumbs *youtube.ThumbnailDetails) string {
	if thumbs != nil {
		if thumbs.Maxres != nil && thumbs.Maxres.Url != "" {
			return thumbs.Maxres.Url
		}
		if thumbs.Standard != nil && thumbs.Standard.Url != "" {
			return thumbs.Standard.Url
		}
		if thumbs.High != nil && thumbs.High.Url != "" {
			return thumbs.High.Url
		}
		if thumbs.Medium != nil && thumbs.Medium.Url != "" {
			return thumbs.Medium.Url
		}
	}
	return fmt.Sprintf("https://i.ytimg.com/vi/%s/hqdefault.jpg", videoID)
}
