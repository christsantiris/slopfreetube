package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"slopfreetube/internal/db"
	"slopfreetube/internal/pipeline"
)

type minerFunc func(context.Context, pipeline.MineRequest) (pipeline.MineResult, error)

func (f minerFunc) RunFullPipeline(ctx context.Context, req pipeline.MineRequest) (pipeline.MineResult, error) {
	return f(ctx, req)
}

type observingRecorder struct {
	*httptest.ResponseRecorder
	flushed chan string
}

func (r *observingRecorder) Flush() {
	r.ResponseRecorder.Flush()
	r.flushed <- r.Body.String()
}

func streamRequest(topic db.Topic) *http.Request {
	form := url.Values{"topic_id": {strconv.FormatInt(topic.ID, 10)}, "max_subs": {"50000"}, "min_minutes": {"5"}, "batch_size": {"10"}}
	r := httptest.NewRequest(http.MethodPost, "/mine", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Accept", "application/x-ndjson")
	return r
}

func TestMiningFlushesVideoWhilePipelineIsStillRunning(t *testing.T) {
	srv, store := newTestServer(t)
	topic, _ := store.AddTopic(context.Background(), "travel")
	release := make(chan struct{})
	defer close(release)
	srv.miner = minerFunc(func(ctx context.Context, req pipeline.MineRequest) (pipeline.MineResult, error) {
		video := db.Video{ID: "live1", TopicID: topic.ID, TopicName: topic.Name, Title: "Firsthand travel", ChannelID: "creator", SubscriberCount: 2000, DurationSeconds: 600, AuthenticityScore: 95}
		if err := store.UpsertVideo(ctx, video); err != nil {
			return pipeline.MineResult{}, err
		}
		req.OnProgress(pipeline.MineProgress{Phase: "auditing", SavedCount: 1, TargetResults: 10, Video: &video})
		select {
		case <-release:
		case <-ctx.Done():
			return pipeline.MineResult{}, ctx.Err()
		}
		return pipeline.MineResult{Stats: pipeline.MineStats{SavedCount: 1, TargetResults: 10, AuditedCount: 1, StopReason: "Search window finished."}}, nil
	})
	rec := &observingRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan string, 20)}
	done := make(chan struct{})
	go func() { srv.Handler().ServeHTTP(rec, streamRequest(topic)); close(done) }()
	for {
		select {
		case body := <-rec.flushed:
			if !strings.Contains(body, `"type":"video"`) {
				continue
			}
			if !strings.Contains(body, `video-card-live1`) {
				t.Fatalf("streamed event did not contain a card: %s", body)
			}
			select {
			case <-done:
				t.Fatal("video was only sent after the pipeline finished")
			default:
			}
			goto receivedVideo
		case <-time.After(5 * time.Second):
			t.Fatal("no video was flushed during the audit")
		}
	}
receivedVideo:
	// A second click must not start another paid API run for the same topic.
	duplicate := httptest.NewRecorder()
	srv.Handler().ServeHTTP(duplicate, streamRequest(topic))
	if !strings.Contains(duplicate.Body.String(), "already running") {
		t.Fatalf("duplicate run was not blocked: %s", duplicate.Body.String())
	}
	release <- struct{}{}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream never completed")
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/x-ndjson") || rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatal("missing streaming response headers")
	}
	decoder := json.NewDecoder(strings.NewReader(rec.Body.String()))
	var types []string
	for decoder.More() {
		var event mineEvent
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		types = append(types, event.Type)
	}
	if strings.Join(types, ",") != "workspace,video,status,status,done" {
		t.Fatalf("unexpected event order: %v", types)
	}
	history, err := store.ListSearchHistory(context.Background(), 10)
	if err != nil || len(history) != 1 || history[0].ResultsCount != 1 {
		t.Fatalf("completed stream must record history: %+v %v", history, err)
	}
	if len(srv.miningTopics) != 0 {
		t.Fatal("finished mining run was not released")
	}
}

type disconnectingWriter struct {
	header http.Header
	writes int
}

func (w *disconnectingWriter) Header() http.Header { return w.header }
func (w *disconnectingWriter) WriteHeader(int)     {}
func (w *disconnectingWriter) Flush()              {}
func (w *disconnectingWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, errors.New("client disconnected")
	}
	return len(p), nil
}

func TestDisconnectCancelsMiningAndReleasesTopic(t *testing.T) {
	srv, store := newTestServer(t)
	topic, _ := store.AddTopic(context.Background(), "travel")
	srv.miner = minerFunc(func(ctx context.Context, req pipeline.MineRequest) (pipeline.MineResult, error) {
		video := db.Video{ID: "live1", TopicID: topic.ID}
		req.OnProgress(pipeline.MineProgress{Video: &video, TargetResults: 10, SavedCount: 1})
		if ctx.Err() == nil {
			t.Fatal("broken stream did not cancel the ongoing API work")
		}
		return pipeline.MineResult{}, ctx.Err()
	})
	w := &disconnectingWriter{header: make(http.Header)}
	srv.Handler().ServeHTTP(w, streamRequest(topic))
	if len(srv.miningTopics) != 0 || w.writes != 2 {
		t.Fatalf("disconnect cleanup failed: active=%v writes=%d", srv.miningTopics, w.writes)
	}
}

func TestStreamingValidationEndsCleanly(t *testing.T) {
	srv, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/mine", nil)
	req.Header.Set("Accept", "application/x-ndjson")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "Add a topic first") || !strings.Contains(rec.Body.String(), `"type":"done"`) {
		t.Fatalf("validation response did not finish cleanly: %s", rec.Body.String())
	}
}
