package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"slopfreetube/internal/config"
	"slopfreetube/internal/db"
)

func newTestServer(t *testing.T) *Server {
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
	return NewServer(cfg, store, "../../static")
}

func TestHomeHealthTopicSaveHideAndPlayerModal(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Handler()

	// 1. Health endpoint returns 200 OK with connected DB.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"db":"connected"`) {
		t.Fatalf("unexpected /health response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Home page renders dark-mode shell with empty topics and preview videos.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "SlopFreeTube") || !strings.Contains(body, "No topics yet") {
		t.Fatalf("expected SlopFreeTube header and empty topics prompt")
	}
	if !strings.Contains(body, "Building an 8-bit breadboard computer!") {
		t.Fatalf("expected preview video card in default 50k feed")
	}

	// 3. Add a topic via HTMX POST /topics.
	form := url.Values{"name": {"Analog Synthesizers"}}
	req := httptest.NewRequest(http.MethodPost, "/topics", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Analog Synthesizers") {
		t.Fatalf("POST /topics failed: code=%d", rec.Code)
	}

	// 4. Toggle Save for Later on a video.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/videos/HyznrdDSSGM/save", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Saved") {
		t.Fatalf("POST /videos/save failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Open HTMX inline YouTube player modal (verifying rel=0).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/player/HyznrdDSSGM", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "youtube.com/embed/HyznrdDSSGM?rel=0") {
		t.Fatalf("GET /player failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Hide a channel and verify it disappears from the feed.
	hideForm := url.Values{
		"channel_id":   {"mock_chan_breadboard"},
		"channel_name": {"Ben Eater (Preview Sample)"},
	}
	req = httptest.NewRequest(http.MethodPost, "/channels/hide", strings.NewReader(hideForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Building an 8-bit breadboard computer!") {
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
