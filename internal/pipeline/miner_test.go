package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/api/option"
	"google.golang.org/api/youtube/v3"

	"slopfreetube/internal/config"
	"slopfreetube/internal/db"
)

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Fake the actual YouTube HTTP boundary: only relevance/medium has results;
// other searches are exhausted immediately. This catches accidental restarts,
// missing page tokens, and duplicate audits without spending API quota.
func testMiner(t *testing.T, pages [][]string) (*Miner, db.Topic, *atomic.Int32) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	topic, err := store.AddTopic(context.Background(), "travel")
	if err != nil {
		t.Fatal(err)
	}
	searches := &atomic.Int32{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch path.Base(r.URL.Path) {
		case "search":
			searches.Add(1)
			if r.URL.Query().Get("maxResults") != "50" || r.URL.Query().Get("q") != "travel" {
				t.Errorf("unexpected search: %s", r.URL.RawQuery)
			}
			response := youtube.SearchListResponse{}
			if r.URL.Query().Get("order") == "relevance" && r.URL.Query().Get("videoDuration") == "medium" {
				page := 0
				if token := r.URL.Query().Get("pageToken"); token != "" {
					var err error
					page, err = strconv.Atoi(token)
					if err != nil {
						t.Errorf("bad page token: %s", token)
					}
				}
				if page < len(pages) {
					for _, id := range pages[page] {
						response.Items = append(response.Items, &youtube.SearchResult{Id: &youtube.ResourceId{VideoId: id}})
					}
					if page+1 < len(pages) {
						response.NextPageToken = strconv.Itoa(page + 1)
					}
				}
			}
			_ = json.NewEncoder(w).Encode(response)
		case "videos":
			response := youtube.VideoListResponse{}
			for _, id := range strings.Split(strings.Join(r.URL.Query()["id"], ","), ",") {
				duration := "PT10M"
				if id == "short" {
					duration = "PT1M"
				}
				response.Items = append(response.Items, &youtube.Video{
					Id: id, Snippet: &youtube.VideoSnippet{Title: "Travel " + id, ChannelId: id, ChannelTitle: "Creator " + id},
					ContentDetails: &youtube.VideoContentDetails{Duration: duration},
					Status:         &youtube.VideoStatus{Embeddable: true},
					Statistics:     &youtube.VideoStatistics{ViewCount: 1000, LikeCount: 100},
				})
			}
			_ = json.NewEncoder(w).Encode(response)
		case "channels":
			response := youtube.ChannelListResponse{}
			for _, id := range strings.Split(strings.Join(r.URL.Query()["id"], ","), ",") {
				subs := uint64(1000)
				if id == "big" {
					subs = 500000
				}
				response.Items = append(response.Items, &youtube.Channel{
					Id: id, Statistics: &youtube.ChannelStatistics{SubscriberCount: subs},
				})
			}
			_ = json.NewEncoder(w).Encode(response)
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client := &http.Client{Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		return recorder.Result(), nil
	})}
	svc, err := youtube.NewService(context.Background(), option.WithEndpoint("https://youtube.test/"), option.WithHTTPClient(client), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	miner := NewMiner(config.Config{YouTubeAPIKey: "test-youtube", GeminiAPIKey: "test-gemini", AuditBatchSize: 10}, store)
	miner.newYouTubeService = func(context.Context, string) (*youtube.Service, error) { return svc, nil }
	miner.discoverOffPlatform = func(context.Context, string, string, string) ([]Candidate, string, error) { return nil, "", nil }
	miner.auditShortlist = func(ctx context.Context, _, _, _ string, videos []db.Video, _ int, _ func(db.Video)) ([]db.Video, AuditBatchStats, error) {
		stats := AuditBatchStats{AuditedCount: len(videos), RejectedReasons: make(map[string]string)}
		var verified []db.Video
		for _, video := range videos {
			if strings.HasPrefix(video.ID, "slop") {
				stats.DroppedAISlop++
				stats.RejectedReasons[video.ID] = "slop: synthetic voice"
				continue
			}
			video.AuthenticityScore = 95
			video.AuthenticityNote = "Firsthand footage and natural narration."
			verified = append(verified, video)
		}
		return verified, stats, nil
	}
	return miner, topic, searches
}

func TestMinerRefillsAfterRejectionsAndPagesPastLargeCreators(t *testing.T) {
	miner, topic, searches := testMiner(t, [][]string{
		{"big", "known", "slop1", "human1"},
		{"human1", "human2", "human3", "hidden", "short"},
		{"never-needed"},
	})
	ctx := context.Background()
	if err := miner.store.UpsertVideo(ctx, db.Video{ID: "known", TopicID: topic.ID, AuthenticityScore: 95}); err != nil {
		t.Fatal(err)
	}
	if err := miner.store.HideChannel(ctx, "hidden", "Hidden Creator"); err != nil {
		t.Fatal(err)
	}
	result, err := miner.RunFullPipeline(ctx, MineRequest{Topic: topic, MaxSubs: 50000, MinDurationSeconds: 300, MaxResults: 3})
	if err != nil {
		t.Fatal(err)
	}
	st := result.Stats
	if st.SavedCount != 3 || len(result.Videos) != 3 || st.AuditedCount != 4 || st.DroppedAISlop != 1 {
		t.Fatalf("expected replacements to fill verified target: %+v", st)
	}
	if st.DroppedAlreadySeen != 1 || st.DroppedOverSubs != 1 || st.DroppedHidden != 1 || st.DroppedTooShort != 1 {
		t.Fatalf("hard filters were bypassed or counted duplicates: %+v", st)
	}
	if st.SearchRounds != 2 || st.SearchRequests != 5 || searches.Load() != 5 {
		t.Fatalf("expected four initial searches and one continuation: %+v, actual=%d", st, searches.Load())
	}
	for _, video := range result.Videos {
		if !strings.HasPrefix(video.ID, "human") {
			t.Fatalf("unexpected saved video: %+v", video)
		}
		if _, err := miner.store.GetVideo(ctx, video.ID); err != nil {
			t.Fatalf("verified video was not persisted: %v", err)
		}
	}
	known, err := miner.store.KnownVideoIDs(ctx)
	if err != nil || !known["slop1"] {
		t.Fatalf("rejected slop must be remembered: %v %v", known, err)
	}
}

func TestMinerKeepsReplacementQueueBeforeRequestingMorePages(t *testing.T) {
	miner, topic, searches := testMiner(t, [][]string{{"slop1", "slop2", "human1", "human2", "human3"}, {"never-needed"}})
	result, err := miner.RunFullPipeline(context.Background(), MineRequest{Topic: topic, MaxSubs: 50000, MaxResults: 3})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stats.SavedCount != 3 || result.Stats.AuditedCount != 5 || searches.Load() != 4 {
		t.Fatalf("expected all eligible candidates to remain available after first audit: %+v searches=%d", result.Stats, searches.Load())
	}
}

func TestMinerBoundsSearchAndAuditWork(t *testing.T) {
	t.Run("page limit", func(t *testing.T) {
		miner, topic, searches := testMiner(t, [][]string{{"big"}, {"big"}, {"big"}, {"never-needed"}})
		result, err := miner.RunFullPipeline(context.Background(), MineRequest{Topic: topic, MaxSubs: 50000, MaxResults: 3})
		if err != nil {
			t.Fatal(err)
		}
		if result.Stats.SearchRounds != 3 || searches.Load() != 6 || result.Stats.UniqueCandidates != 1 || result.Stats.SavedCount != 0 {
			t.Fatalf("search must be bounded and deduplicated: %+v searches=%d", result.Stats, searches.Load())
		}
	})
	t.Run("audit limit", func(t *testing.T) {
		var ids []string
		for i := 0; i < 20; i++ {
			ids = append(ids, fmt.Sprintf("slop%d", i))
		}
		miner, topic, _ := testMiner(t, [][]string{ids})
		result, err := miner.RunFullPipeline(context.Background(), MineRequest{Topic: topic, MaxResults: 3})
		if err != nil {
			t.Fatal(err)
		}
		if result.Stats.AuditedCount != 9 || result.Stats.SavedCount != 0 || !strings.Contains(result.Stats.StopReason, "Audit limit") {
			t.Fatalf("audit work must stop at three times the target: %+v", result.Stats)
		}
	})
}

func TestMinerStopsOnAuditOutageWithoutRejectingVideos(t *testing.T) {
	miner, topic, searches := testMiner(t, [][]string{{"human1", "human2", "human3"}, {"never-needed"}})
	miner.auditShortlist = func(context.Context, string, string, string, []db.Video, int, func(db.Video)) ([]db.Video, AuditBatchStats, error) {
		return nil, AuditBatchStats{AuditFailed: 2, Warnings: []string{"API key not valid"}}, nil
	}
	result, err := miner.RunFullPipeline(context.Background(), MineRequest{Topic: topic, MaxResults: 2})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stats.AuditFailed != 2 || searches.Load() != 4 || !strings.Contains(result.Stats.StopReason, "audits failed") {
		t.Fatalf("must stop backfilling on API failure: %+v", result.Stats)
	}
	known, err := miner.store.KnownVideoIDs(context.Background())
	if err != nil || len(known) != 0 {
		t.Fatalf("failed audits must remain retryable: %+v %v", known, err)
	}
}

func TestMinerKeepsVerifiedResultsWhenDeadlineExpires(t *testing.T) {
	miner, topic, _ := testMiner(t, [][]string{{"human1", "human2"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	miner.auditShortlist = func(_ context.Context, _, _, _ string, videos []db.Video, _ int, _ func(db.Video)) ([]db.Video, AuditBatchStats, error) {
		cancel()
		v := videos[0]
		v.AuthenticityScore = 95
		return []db.Video{v}, AuditBatchStats{AuditedCount: 1, AuditFailed: 1}, nil
	}
	result, err := miner.RunFullPipeline(ctx, MineRequest{Topic: topic, MaxResults: 2})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stats.SavedCount != 1 || !strings.Contains(result.Stats.StopReason, "time limit") {
		t.Fatalf("must retain completed work on deadline: %+v", result.Stats)
	}
	if _, err := miner.store.GetVideo(context.Background(), result.Videos[0].ID); err != nil {
		t.Fatal(err)
	}
}

func TestMinerContinuesPastThreeVerifiedVideos(t *testing.T) {
	firstPage := []string{"human1", "human2", "human3"}
	for i := 0; i < 7; i++ {
		firstPage = append(firstPage, fmt.Sprintf("slop%d", i))
	}
	var secondPage []string
	for i := 4; i <= 10; i++ {
		secondPage = append(secondPage, fmt.Sprintf("human%d", i))
	}
	miner, topic, _ := testMiner(t, [][]string{firstPage, secondPage})
	result, err := miner.RunFullPipeline(context.Background(), MineRequest{Topic: topic, MaxSubs: 50000, MinDurationSeconds: 300, MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stats.SavedCount != 10 || result.Stats.AuditedCount != 17 || result.Stats.DroppedAISlop != 7 {
		t.Fatalf("expected to replace seven rejections instead of stopping at three results: %+v", result.Stats)
	}
}

func TestMinerPublishesPersistedVideoBeforeAuditBatchReturns(t *testing.T) {
	miner, topic, _ := testMiner(t, [][]string{{"human1"}})
	progressCalls := 0
	miner.auditShortlist = func(_ context.Context, _, _, _ string, videos []db.Video, _ int, onVerified func(db.Video)) ([]db.Video, AuditBatchStats, error) {
		video := videos[0]
		video.AuthenticityScore = 95
		onVerified(video)
		if progressCalls != 1 {
			t.Fatalf("expected publication before the batch returns, got %d", progressCalls)
		}
		return []db.Video{video}, AuditBatchStats{AuditedCount: 1}, nil
	}
	result, err := miner.RunFullPipeline(context.Background(), MineRequest{
		Topic: topic, MaxResults: 1,
		OnProgress: func(progress MineProgress) {
			if progress.Video == nil {
				return
			}
			progressCalls++
			if progress.SavedCount != 1 || progress.TargetResults != 1 {
				t.Fatalf("incorrect progress: %+v", progress)
			}
			if _, err := miner.store.GetVideo(context.Background(), progress.Video.ID); err != nil {
				t.Fatalf("video published before persistence: %v", err)
			}
		},
	})
	if err != nil || result.Stats.SavedCount != 1 || progressCalls != 1 {
		t.Fatalf("callbacks and final results must not double-save or double-publish: %+v %d %v", result.Stats, progressCalls, err)
	}
}
