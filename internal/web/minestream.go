package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/a-h/templ"

	"slopfreetube/internal/pipeline"
	"slopfreetube/internal/ui"
)

// A POST response of newline-delimited events lets the browser render each
// verified card while the request and concurrent audits are still running.
type mineEvent struct {
	Type            string `json:"type"`
	HTML            string `json:"html,omitempty"`
	VideoID         string `json:"videoID,omitempty"`
	TopicID         int64  `json:"topicID,omitempty"`
	SubscriberCount int    `json:"subscriberCount,omitempty"`
	DurationSeconds int    `json:"durationSeconds,omitempty"`
}

type mineStream struct {
	ctx    context.Context
	w      http.ResponseWriter
	cancel context.CancelFunc
	failed bool
}

func newMineStream(ctx context.Context, w http.ResponseWriter, r *http.Request, cancel context.CancelFunc) *mineStream {
	if !strings.Contains(r.Header.Get("Accept"), "application/x-ndjson") {
		return nil
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	return &mineStream{ctx: ctx, w: w, cancel: cancel}
}

func (s *mineStream) send(event mineEvent) bool {
	if s.failed {
		return false
	}
	if err := json.NewEncoder(s.w).Encode(event); err != nil {
		s.failed = true
		s.cancel()
		return false
	}
	if err := http.NewResponseController(s.w).Flush(); err != nil {
		s.failed = true
		s.cancel()
		return false
	}
	return true
}

func (s *mineStream) render(event mineEvent, component templ.Component) bool {
	var html bytes.Buffer
	if err := component.Render(s.ctx, &html); err != nil {
		s.failed = true
		s.cancel()
		return false
	}
	event.HTML = html.String()
	return s.send(event)
}

func miningProgressStatus(topic string, progress pipeline.MineProgress) ui.MineStatus {
	phase := "Finding videos…"
	switch progress.Phase {
	case "filtering":
		phase = "Checking video details…"
	case "auditing":
		phase = "Auditing videos…"
	}
	return ui.MineStatus{
		Kind:   "info",
		Title:  fmt.Sprintf("Mining %q — %d of up to %d added", topic, progress.SavedCount, progress.TargetResults),
		Detail: phase + " Verified videos appear below as each audit finishes. You can browse while mining continues.",
	}
}
