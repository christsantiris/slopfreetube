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

// searchSpec describes a single clean YouTube search call (no broken OR precedence).
type searchSpec struct {
	query           string
	order           string // "relevance", "date", "viewCount"
	duration        string // "medium" (4-20m) or "long" (>20m)
	maxResults      int64
	publishedAfter  time.Time
	publishedBefore time.Time
}

// NewYouTubeService creates an authenticated YouTube Data API v3 client using an API key.
func NewYouTubeService(ctx context.Context, apiKey string) (*youtube.Service, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("YOUTUBE_API_KEY is not configured")
	}
	return youtube.NewService(ctx, option.WithAPIKey(apiKey))
}

// buildRotatingSearchSpecs returns two clean YouTube searches kept strictly on the user's
// exact topic (rotating across sort orders, exact-phrase matching, and time windows so
// multi-word topics like "buying a business" never get hijacked by extra suffix words).
func buildRotatingSearchSpecs(topic string, minePass int, now time.Time) []searchSpec {
	t := strings.TrimSpace(topic)

	switch minePass {
	case 0:
		// Pass 0: Best recent relevant medium & long-form videos directly on topic.
		return []searchSpec{
			{
				query:          t,
				order:          "relevance",
				duration:       "medium",
				maxResults:     35,
				publishedAfter: now.AddDate(-1, 0, 0),
			},
			{
				query:          t,
				order:          "relevance",
				duration:       "long",
				maxResults:     25,
				publishedAfter: now.AddDate(-2, 0, 0),
			},
		}
	case 1:
		// Pass 1: Proven 1-to-4-year archive directly on topic (great depth without keyword drift).
		return []searchSpec{
			{
				query:           t,
				order:           "relevance",
				duration:        "medium",
				maxResults:      35,
				publishedAfter:  now.AddDate(-4, 0, 0),
				publishedBefore: now.AddDate(-1, 0, 0),
			},
			{
				query:           t,
				order:           "relevance",
				duration:        "long",
				maxResults:      25,
				publishedAfter:  now.AddDate(-4, 0, 0),
				publishedBefore: now.AddDate(-1, 0, 0),
			},
		}
	case 2:
		// Pass 2: Fresh recent uploads sorted by upload date.
		return []searchSpec{
			{
				query:          t,
				order:          "date",
				duration:       "medium",
				maxResults:     35,
				publishedAfter: now.AddDate(0, -3, 0),
			},
			{
				query:          t,
				order:          "date",
				duration:       "long",
				maxResults:     25,
				publishedAfter: now.AddDate(0, -6, 0),
			},
		}
	case 3:
		// Pass 3: Strong view-count classics directly on topic.
		return []searchSpec{
			{
				query:          t,
				order:          "viewCount",
				duration:       "medium",
				maxResults:     35,
				publishedAfter: now.AddDate(-2, 0, 0),
			},
			{
				query:          t,
				order:          "viewCount",
				duration:       "long",
				maxResults:     25,
				publishedAfter: now.AddDate(-3, 0, 0),
			},
		}
	case 4:
		// Pass 4: Exact-quoted phrase search (ideal for multi-word topics like "buying a business").
		exactQuery := fmt.Sprintf("%q", t)
		return []searchSpec{
			{
				query:          exactQuery,
				order:          "relevance",
				duration:       "medium",
				maxResults:     35,
				publishedAfter: now.AddDate(-5, 0, 0),
			},
			{
				query:          exactQuery,
				order:          "relevance",
				duration:       "long",
				maxResults:     25,
				publishedAfter: now.AddDate(-5, 0, 0),
			},
		}
	default:
		// Pass 5+: Step backwards in 12-month historical windows so repeated mining never runs dry.
		shiftYears := minePass - 3
		windowEnd := now.AddDate(-shiftYears, 0, 0)
		windowStart := windowEnd.AddDate(-1, 0, 0)
		return []searchSpec{
			{
				query:           t,
				order:           "relevance",
				duration:        "medium",
				maxResults:      35,
				publishedAfter:  windowStart,
				publishedBefore: windowEnd,
			},
			{
				query:           t,
				order:           "relevance",
				duration:        "long",
				maxResults:      25,
				publishedAfter:  windowStart.AddDate(-1, 0, 0),
				publishedBefore: windowEnd,
			},
		}
	}
}

// DiscoverYouTubeOutliers runs Stage 1 Track B using rotating, topic-natural YouTube searches
// (medium + long durations to bypass Shorts upfront).
func DiscoverYouTubeOutliers(ctx context.Context, svc *youtube.Service, topic string, minePass int) ([]Candidate, error) {
	specs := buildRotatingSearchSpecs(topic, minePass, time.Now().UTC())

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
				Order(sp.order).
				VideoDuration(sp.duration).
				VideoEmbeddable("true").
				RelevanceLanguage("en").
				MaxResults(sp.maxResults).
				Context(ctx)

			if !sp.publishedAfter.IsZero() {
				call = call.PublishedAfter(sp.publishedAfter.Format(time.RFC3339))
			}
			if !sp.publishedBefore.IsZero() {
				call = call.PublishedBefore(sp.publishedBefore.Format(time.RFC3339))
			}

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
