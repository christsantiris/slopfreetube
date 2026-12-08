package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"slopfreetube/internal/config"
	"slopfreetube/internal/db"
)

func newTestServer(t *testing.T) (*Server, *db.Store) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.Config{
		Port:              "8080",
		DefaultMaxSubs:    50000,
		DefaultMinMinutes: 5,
		AuditBatchSize:    10,
	}
	return NewServer(cfg, store, "../../static"), store
}

func TestHomeHealthTopicSaveHideAndPlayerModal(t *testing.T) {
	srv, store := newTestServer(t)
	h := srv.Handler()

	// 1. Health endpoint returns 200 OK with connected DB.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"db":"connected"`) {
		t.Fatalf("unexpected /health response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Home page starts cleanly empty (no unrelated mock videos when DB is empty).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "SlopFreeTube") || !strings.Contains(body, "No topics yet") {
		t.Fatalf("expected SlopFreeTube header and empty topics prompt")
	}
	if strings.Contains(body, "Building an 8-bit breadboard computer!") {
		t.Fatalf("did not expect hardcoded unrelated mock videos in live feed")
	}

	// 3. Add a topic via HTMX POST /topics and insert a real Stage 3 verified video.
	form := url.Values{"name": {"Cambodia"}}
	req := httptest.NewRequest(http.MethodPost, "/topics", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Cambodia") {
		t.Fatalf("POST /topics failed: code=%d", rec.Code)
	}

	topics, _ := store.ListTopics(context.Background())
	if len(topics) != 1 {
		t.Fatalf("expected 1 topic, got %d", len(topics))
	}

	err := store.UpsertVideo(context.Background(), db.Video{
		ID:                "cambodiaVid1",
		TopicID:           topics[0].ID,
		TopicName:         topics[0].Name,
		Title:             "Walking Siem Reap Street Markets",
		ChannelID:         "chanCambodia",
		ChannelName:       "Mekong Footsteps",
		SubscriberCount:   8400,
		DurationSeconds:   940,
		ThumbnailURL:      "https://i.ytimg.com/vi/cambodiaVid1/hqdefault.jpg",
		DiscoverySource:   "reddit",
		DiscoveryBadge:    "Praised on Reddit",
		AuthenticityScore: 95,
		AuthenticityNote:  "Real handheld street footage with ambient market audio.",
	})
	if err != nil {
		t.Fatalf("UpsertVideo failed: %v", err)
	}

	// 4. Toggle Save for Later on the verified video.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/videos/cambodiaVid1/save", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Saved") {
		t.Fatalf("POST /videos/save failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Open HTMX inline YouTube player modal (verifying rel=0).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/player/cambodiaVid1", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "youtube.com/embed/cambodiaVid1?rel=0") {
		t.Fatalf("GET /player failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Hide channel and verify the video disappears from the feed.
	hideForm := url.Values{
		"channel_id":   {"chanCambodia"},
		"channel_name": {"Mekong Footsteps"},
	}
	req = httptest.NewRequest(http.MethodPost, "/channels/hide", strings.NewReader(hideForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Walking Siem Reap Street Markets") {
		t.Fatalf("POST /channels/hide did not remove channel video from feed")
	}

	// 7. POST /mine with multiple topics unselected prompts cleanly.
	form2 := url.Values{"name": {"Woodworking"}}
	req = httptest.NewRequest(http.MethodPost, "/topics", strings.NewReader(form2.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.ServeHTTP(httptest.NewRecorder(), req)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mine", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Choose a topic to mine") {
		t.Fatalf("expected prompt to choose a topic, got code=%d", rec.Code)
	}
}

func TestHistoryModalAndResetEndpoints(t *testing.T) {
	srv, store := newTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	topic, _ := store.AddTopic(ctx, "Travel")
	_ = store.UpsertVideo(ctx, db.Video{
		ID: "vidWatch111", TopicID: topic.ID, TopicName: topic.Name,
		Title: "Cycling Across Japan", ChannelID: "chJP", ChannelName: "Pedal North",
		SubscriberCount: 15000, DurationSeconds: 900, ThumbnailURL: "https://i.ytimg.com/vi/vidWatch111/hqdefault.jpg",
		AuthenticityScore: 94, AuthenticityNote: "Real bike-mounted footage.",
	})
	_ = store.RecordSearch(ctx, "Travel", 50000, 5, 1)

	// Opening the player modal must record watch history and emit the Watched OOB pill.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/player/vidWatch111", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="watched-pill-vidWatch111"`) {
		t.Fatalf("GET /player did not emit Watched OOB pill: code=%d", rec.Code)
	}

	// History modal displays both Watch History and Search History entries.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/history", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Cycling Across Japan") || !strings.Contains(body, "Travel") {
		t.Fatalf("GET /history missing expected watch/search entries: code=%d", rec.Code)
	}

	// Reset Watch History.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/history/watch/reset", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Watch history cleared") {
		t.Fatalf("POST /history/watch/reset failed: code=%d", rec.Code)
	}
	wh, _ := store.ListWatchHistory(ctx, 10)
	if len(wh) != 0 {
		t.Fatalf("expected 0 watch history rows, got %d", len(wh))
	}

	// Reset Search History (clears unsaved mined video and search log, keeps topic).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/history/search/reset", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Search &amp; mining history cleared") && !strings.Contains(rec.Body.String(), "Search & mining history cleared") {
		t.Fatalf("POST /history/search/reset failed: code=%d", rec.Code)
	}
	sh, _ := store.ListSearchHistory(ctx, 10)
	vids, _ := store.ListVideos(ctx, db.VideoFilter{})
	topics, _ := store.ListTopics(ctx)
	if len(sh) != 0 || len(vids) != 0 || len(topics) != 1 {
		t.Fatalf("unexpected state after search reset: sh=%d vids=%d topics=%d", len(sh), len(vids), len(topics))
	}

	// Full Database Reset.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/history/reset-all", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Database completely reset") {
		t.Fatalf("POST /history/reset-all failed: code=%d", rec.Code)
	}
	topicsAfter, _ := store.ListTopics(ctx)
	if len(topicsAfter) != 0 {
		t.Fatalf("expected 0 topics after full DB reset, got %d", len(topicsAfter))
	}
}
