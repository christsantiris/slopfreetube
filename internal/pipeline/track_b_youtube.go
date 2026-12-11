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

// buildRotatingSearchSpecs mixes relevant archive results with recent uploads so
// popular channels cannot occupy the entire discovery pool. Queries stay on topic.
func buildRotatingSearchSpecs(topic string, minePass int, now time.Time) []searchSpec {
	specs := buildPrimarySearchSpecs(topic, minePass, now)
	otherOrder := "date"
	if specs[0].order == "date" {
		otherOrder = "relevance"
	}
	for _, duration := range []string{"medium", "long"} {
		specs = append(specs, searchSpec{
			query: strings.TrimSpace(topic), order: otherOrder, duration: duration,
			maxResults: 50, publishedAfter: now.AddDate(-1, 0, 0),
		})
	}
	for i := range specs {
		specs[i].maxResults = 50
	}
	return specs
}

func buildPrimarySearchSpecs(topic string, minePass int, now time.Time) []searchSpec {
	t := strings.TrimSpace(topic)

	// Revisit current uploads regularly instead of eventually searching before YouTube existed.
	switch minePass % 6 {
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
		// Archive passes cycle through older windows while other searches cover recent uploads.
		shiftYears := 2 + (minePass/6)%8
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

// youtubeDiscovery retains each search's page token for the duration of a mining run.
// Each Next call fetches one page per active search, never restarting an exhausted search.
type youtubeDiscovery struct {
	svc      *youtube.Service
	cursors  []searchCursor
	seen     map[string]bool
	requests int
}

type searchCursor struct {
	spec      searchSpec
	pageToken string
	done      bool
}

func newYouTubeDiscovery(svc *youtube.Service, topic string, minePass int) *youtubeDiscovery {
	d := &youtubeDiscovery{svc: svc, seen: make(map[string]bool)}
	for _, spec := range buildRotatingSearchSpecs(topic, minePass, time.Now().UTC()) {
		d.cursors = append(d.cursors, searchCursor{spec: spec})
	}
	return d
}

func (d *youtubeDiscovery) exhausted() bool {
	for _, cursor := range d.cursors {
		if !cursor.done {
			return false
		}
	}
	return true
}

func (d *youtubeDiscovery) Next(ctx context.Context) ([]Candidate, error) {
	type pageResult struct {
		response *youtube.SearchListResponse
		err      error
	}
	pages := make([]pageResult, len(d.cursors))
	var wg sync.WaitGroup
	for i, cursor := range d.cursors {
		if cursor.done {
			continue
		}
		d.requests++
		wg.Add(1)
		go func(index int, cursor searchCursor) {
			defer wg.Done()
			sp := cursor.spec
			call := d.svc.Search.List([]string{"id"}).
				Q(sp.query).Type("video").Order(sp.order).
				VideoDuration(sp.duration).VideoEmbeddable("true").
				RelevanceLanguage("en").MaxResults(sp.maxResults).Context(ctx)
			if cursor.pageToken != "" {
				call = call.PageToken(cursor.pageToken)
			}
			if !sp.publishedAfter.IsZero() {
				call = call.PublishedAfter(sp.publishedAfter.Format(time.RFC3339))
			}
			if !sp.publishedBefore.IsZero() {
				call = call.PublishedBefore(sp.publishedBefore.Format(time.RFC3339))
			}
			pages[index].response, pages[index].err = call.Do()
		}(i, cursor)
	}
	wg.Wait()

	var candidates []Candidate
	var firstErr error
	for i, page := range pages {
		if d.cursors[i].done {
			continue
		}
		if page.err != nil {
			d.cursors[i].done = true
			if firstErr == nil {
				firstErr = page.err
			}
			continue
		}
		d.cursors[i].pageToken = page.response.NextPageToken
		d.cursors[i].done = page.response.NextPageToken == ""
		for _, item := range page.response.Items {
			if item == nil || item.Id == nil || item.Id.VideoId == "" || d.seen[item.Id.VideoId] {
				continue
			}
			vid := item.Id.VideoId
			d.seen[vid] = true
			candidates = append(candidates, Candidate{
				VideoID: vid, DiscoverySource: "outlier", DiscoveryBadge: "Small-channel outlier",
			})
		}
	}
	if firstErr != nil {
		return candidates, fmt.Errorf("youtube search failed: %w", firstErr)
	}
	return candidates, nil
}

// DiscoverYouTubeOutliers returns the first discovery page. The miner uses the
// stateful discovery cursor directly so it can continue when filtering leaves too few results.
func DiscoverYouTubeOutliers(ctx context.Context, svc *youtube.Service, topic string, minePass int) ([]Candidate, error) {
	return newYouTubeDiscovery(svc, topic, minePass).Next(ctx)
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
