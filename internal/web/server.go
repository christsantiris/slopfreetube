package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"slopfreetube/internal/config"
	"slopfreetube/internal/db"
	"slopfreetube/internal/pipeline"
	"slopfreetube/internal/ui"
)

type videoMiner interface {
	RunFullPipeline(context.Context, pipeline.MineRequest) (pipeline.MineResult, error)
}

// Server wires HTTP routes, SQLite persistence, and templ/HTMX UI rendering.
type Server struct {
	cfg          config.Config
	store        *db.Store
	miner        videoMiner
	staticDir    string
	mux          *http.ServeMux
	miningMu     sync.Mutex
	miningTopics map[int64]bool
}

// NewServer constructs the HTTP router and registers all SlopFreeTube endpoints.
func NewServer(cfg config.Config, store *db.Store, staticDir string) *Server {
	s := &Server{
		cfg:          cfg,
		store:        store,
		miner:        pipeline.NewMiner(cfg, store),
		staticDir:    staticDir,
		mux:          http.NewServeMux(),
		miningTopics: make(map[int64]bool),
	}
	s.routes()
	return s
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.Dir(s.staticDir))))
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /{$}", s.handleHome)
	s.mux.HandleFunc("GET /feed", s.handleFeed)
	s.mux.HandleFunc("POST /topics", s.handleAddTopic)
	s.mux.HandleFunc("DELETE /topics/{id}", s.handleDeleteTopic)
	s.mux.HandleFunc("POST /videos/{id}/save", s.handleToggleSave)
	s.mux.HandleFunc("POST /channels/hide", s.handleHideChannel)
	s.mux.HandleFunc("GET /channels/hidden", s.handleListHiddenChannels)
	s.mux.HandleFunc("DELETE /channels/hidden/{channelID}", s.handleUnhideChannel)
	s.mux.HandleFunc("GET /history", s.handleHistoryModal)
	s.mux.HandleFunc("POST /history/watch/reset", s.handleResetWatchHistory)
	s.mux.HandleFunc("POST /history/search/reset", s.handleResetSearchHistory)
	s.mux.HandleFunc("POST /history/reset-all", s.handleResetAll)
	s.mux.HandleFunc("GET /player/{id}", s.handlePlayerModal)
	s.mux.HandleFunc("POST /mine", s.handleMine)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "error",
			"db":     err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":          "ok",
		"db":              "connected",
		"has_gemini_key":  s.cfg.HasGeminiKey(),
		"has_youtube_key": s.cfg.HasYouTubeKey(),
	})
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	filter := s.parseFilter(r)
	data, err := s.buildPageData(r.Context(), filter, "", nil)
	if err != nil {
		http.Error(w, "failed to load feed", http.StatusInternalServerError)
		log.Printf("handleHome error: %v", err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.HomePage(data).Render(r.Context(), w)
}

func (s *Server) handleFeed(w http.ResponseWriter, r *http.Request) {
	filter := s.parseFilter(r)
	data, err := s.buildPageData(r.Context(), filter, "", nil)
	if err != nil {
		http.Error(w, "failed to refresh feed", http.StatusInternalServerError)
		log.Printf("handleFeed error: %v", err)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Header.Get("HX-Target") == "feed-container" {
		_ = ui.FeedSection(data).Render(r.Context(), w)
		return
	}
	_ = ui.WorkspaceShell(data).Render(r.Context(), w)
}

func (s *Server) handleAddTopic(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	filter := s.parseFilter(r)
	topicName := strings.TrimSpace(r.FormValue("name"))

	var topicErr string
	if topic, err := s.store.AddTopic(r.Context(), topicName); err != nil {
		if errors.Is(err, db.ErrEmptyTopic) {
			topicErr = "Please enter a topic name."
		} else {
			topicErr = "Could not save topic."
			log.Printf("AddTopic error: %v", err)
		}
	} else {
		filter.TopicID = topic.ID
	}

	data, err := s.buildPageData(r.Context(), filter, topicErr, nil)
	if err != nil {
		http.Error(w, "failed to reload workspace", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.WorkspaceShell(data).Render(r.Context(), w)
}

func (s *Server) handleDeleteTopic(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid topic id", http.StatusBadRequest)
		return
	}

	if err := s.store.DeleteTopic(r.Context(), id); err != nil {
		log.Printf("DeleteTopic error: %v", err)
		http.Error(w, "failed to delete topic", http.StatusInternalServerError)
		return
	}

	filter := s.parseFilter(r)
	if filter.TopicID == id {
		filter.TopicID = 0
	}

	data, err := s.buildPageData(r.Context(), filter, "", nil)
	if err != nil {
		http.Error(w, "failed to reload workspace", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.WorkspaceShell(data).Render(r.Context(), w)
}

func (s *Server) handleToggleSave(w http.ResponseWriter, r *http.Request) {
	videoID := strings.TrimSpace(r.PathValue("id"))
	if videoID == "" {
		http.Error(w, "missing video id", http.StatusBadRequest)
		return
	}

	isSaved, err := s.store.ToggleSavedVideo(r.Context(), videoID)
	if err != nil {
		log.Printf("ToggleSavedVideo error: %v", err)
		http.Error(w, "failed to toggle saved state", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.SaveButton(videoID, isSaved).Render(r.Context(), w)
}

func (s *Server) handleHideChannel(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	channelID := strings.TrimSpace(r.FormValue("channel_id"))
	channelName := strings.TrimSpace(r.FormValue("channel_name"))
	if channelName == "" {
		channelName = channelID
	}

	if err := s.store.HideChannel(r.Context(), channelID, channelName); err != nil {
		log.Printf("HideChannel error: %v", err)
		http.Error(w, "failed to hide channel", http.StatusInternalServerError)
		return
	}

	filter := s.parseFilter(r)
	data, err := s.buildPageData(r.Context(), filter, "", nil)
	if err != nil {
		http.Error(w, "failed to reload workspace", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.WorkspaceShell(data).Render(r.Context(), w)
	_ = ui.HiddenCountOOB(data.HiddenCount).Render(r.Context(), w)
}

func (s *Server) handleListHiddenChannels(w http.ResponseWriter, r *http.Request) {
	channels, err := s.store.ListHiddenChannels(r.Context())
	if err != nil {
		log.Printf("ListHiddenChannels error: %v", err)
		http.Error(w, "failed to load hidden channels", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.HiddenChannelsModal(channels).Render(r.Context(), w)
}

func (s *Server) handleUnhideChannel(w http.ResponseWriter, r *http.Request) {
	channelID := strings.TrimSpace(r.PathValue("channelID"))
	if err := s.store.UnhideChannel(r.Context(), channelID); err != nil {
		log.Printf("UnhideChannel error: %v", err)
		http.Error(w, "failed to restore channel", http.StatusInternalServerError)
		return
	}

	filter := s.parseFilter(r)
	data, err := s.buildPageData(r.Context(), filter, "", nil)
	if err != nil {
		http.Error(w, "failed to reload workspace", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.WorkspaceShell(data).Render(r.Context(), w)
	_ = ui.HiddenCountOOB(data.HiddenCount).Render(r.Context(), w)
}

func (s *Server) handlePlayerModal(w http.ResponseWriter, r *http.Request) {
	videoID := strings.TrimSpace(r.PathValue("id"))
	if videoID == "" {
		http.Error(w, "missing video id", http.StatusBadRequest)
		return
	}

	video, err := s.store.GetVideo(r.Context(), videoID)
	if err != nil {
		http.Error(w, "video not found", http.StatusNotFound)
		return
	}

	// Record watch history automatically when opening a video in the inline player.
	if err := s.store.RecordWatch(r.Context(), video.ID, video.Title, video.ChannelName); err != nil {
		log.Printf("RecordWatch error: %v", err)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.PlayerModal(video).Render(r.Context(), w)
	_ = ui.WatchedPillOOB(video.ID).Render(r.Context(), w)
}

func (s *Server) handleHistoryModal(w http.ResponseWriter, r *http.Request) {
	watchHistory, err := s.store.ListWatchHistory(r.Context(), 25)
	if err != nil {
		log.Printf("ListWatchHistory error: %v", err)
		http.Error(w, "failed to load watch history", http.StatusInternalServerError)
		return
	}
	searchHistory, err := s.store.ListSearchHistory(r.Context(), 25)
	if err != nil {
		log.Printf("ListSearchHistory error: %v", err)
		http.Error(w, "failed to load search history", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.HistoryResetModal(ui.HistoryModalData{
		WatchHistory:  watchHistory,
		SearchHistory: searchHistory,
	}).Render(r.Context(), w)
}

func (s *Server) handleResetWatchHistory(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	filter := s.parseFilter(r)

	cleared, err := s.store.ClearWatchHistory(r.Context())
	if err != nil {
		log.Printf("ClearWatchHistory error: %v", err)
		http.Error(w, "failed to reset watch history", http.StatusInternalServerError)
		return
	}

	status := ui.MineStatus{
		Kind:   "success",
		Title:  "Watch history cleared",
		Detail: fmt.Sprintf("Removed %d watched video record(s) and cleared all Watched badges. Your topics, feed, saved videos, and hidden channels were kept intact.", cleared),
	}
	data, err := s.buildPageData(r.Context(), filter, "", &status)
	if err != nil {
		http.Error(w, "failed to reload workspace", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.WorkspaceShell(data).Render(r.Context(), w)
}

func (s *Server) handleResetSearchHistory(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	filter := s.parseFilter(r)

	searchesCleared, videosCleared, err := s.store.ClearSearchHistory(r.Context())
	if err != nil {
		log.Printf("ClearSearchHistory error: %v", err)
		http.Error(w, "failed to reset search history", http.StatusInternalServerError)
		return
	}

	status := ui.MineStatus{
		Kind:   "success",
		Title:  "Search & mining history cleared",
		Detail: fmt.Sprintf("Cleared %d search record(s), removed %d unsaved mined video(s), and reset all topics to Pass #1. Your Topics, Saved videos, and Hidden Channels were preserved.", searchesCleared, videosCleared),
	}
	data, err := s.buildPageData(r.Context(), filter, "", &status)
	if err != nil {
		http.Error(w, "failed to reload workspace", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.WorkspaceShell(data).Render(r.Context(), w)
}

func (s *Server) handleResetAll(w http.ResponseWriter, r *http.Request) {
	if err := s.store.PurgeAllData(r.Context()); err != nil {
		log.Printf("PurgeAllData error: %v", err)
		http.Error(w, "failed to purge database", http.StatusInternalServerError)
		return
	}

	filter := ui.FilterState{
		TopicID:    0,
		MaxSubs:    s.cfg.DefaultMaxSubs,
		MinMinutes: s.cfg.DefaultMinMinutes,
		BatchSize:  s.cfg.AuditBatchSize,
		SavedOnly:  false,
	}
	status := ui.MineStatus{
		Kind:   "info",
		Title:  "Database completely reset",
		Detail: "All topics, mined videos, saved bookmarks, hidden channels, watch history, and search history have been purged. You're starting from a clean slate!",
	}
	data, err := s.buildPageData(r.Context(), filter, "", &status)
	if err != nil {
		http.Error(w, "failed to reload workspace", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.WorkspaceShell(data).Render(r.Context(), w)
	_ = ui.HiddenCountOOB(0).Render(r.Context(), w)
}

func (s *Server) handleMine(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	filter := s.parseFilter(r)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stream := newMineStream(ctx, w, r, cancel)

	renderWithStatus := func(status ui.MineStatus) {
		if stream != nil {
			stream.render(mineEvent{Type: "status"}, ui.MineStatusBanner(status))
			stream.send(mineEvent{Type: "done"})
			return
		}
		data, err := s.buildPageData(r.Context(), filter, "", &status)
		if err != nil {
			http.Error(w, "failed to reload workspace", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = ui.WorkspaceShell(data).Render(r.Context(), w)
	}

	// Resolve which topic to mine.
	var targetTopic db.Topic
	if filter.TopicID > 0 {
		t, err := s.store.GetTopic(r.Context(), filter.TopicID)
		if err != nil {
			renderWithStatus(ui.MineStatus{
				Kind:   "error",
				Title:  "Selected topic not found",
				Detail: "Please select an existing topic chip above and try again.",
			})
			return
		}
		targetTopic = t
	} else {
		topics, err := s.store.ListTopics(r.Context())
		if err != nil || len(topics) == 0 {
			renderWithStatus(ui.MineStatus{
				Kind:   "info",
				Title:  "Add a topic first",
				Detail: "Type an interest in the top-right box (e.g., Woodworking, Analog Synthesizers, Vintage Watches), click + Add, and then click Mine New Videos.",
			})
			return
		}
		if len(topics) == 1 {
			targetTopic = topics[0]
			filter.TopicID = targetTopic.ID
		} else {
			renderWithStatus(ui.MineStatus{
				Kind:   "info",
				Title:  "Choose a topic to mine",
				Detail: "Click one of your topic chips above (instead of All Topics) so we mine fresh videos specifically for that interest without wasting API quota.",
			})
			return
		}
	}

	// Avoid overlapping searches for the same topic across tabs or repeat clicks.
	s.miningMu.Lock()
	alreadyMining := s.miningTopics[targetTopic.ID]
	if !alreadyMining {
		s.miningTopics[targetTopic.ID] = true
	}
	s.miningMu.Unlock()
	if alreadyMining {
		renderWithStatus(ui.MineStatus{Kind: "info", Title: "Mining is already running for this topic", Detail: "Let the current search finish before starting another."})
		return
	}
	defer func() {
		s.miningMu.Lock()
		delete(s.miningTopics, targetTopic.ID)
		s.miningMu.Unlock()
	}()

	filter.SavedOnly = false
	var onProgress func(pipeline.MineProgress)
	if stream != nil {
		status := miningProgressStatus(targetTopic.Name, pipeline.MineProgress{TargetResults: filter.BatchSize})
		data, err := s.buildPageData(ctx, filter, "", &status)
		if err != nil {
			renderWithStatus(ui.MineStatus{Kind: "error", Title: "Could not load the feed", Detail: "Refresh the page and try mining again."})
			return
		}
		if !stream.render(mineEvent{Type: "workspace"}, ui.WorkspaceShell(data)) {
			return
		}
		onProgress = func(progress pipeline.MineProgress) {
			if v := progress.Video; v != nil {
				// A channel may have been hidden while its audit was in flight.
				hidden, err := s.store.HiddenChannelIDs(ctx)
				if err == nil && !hidden[v.ChannelID] {
					stream.render(mineEvent{Type: "video", VideoID: v.ID, TopicID: v.TopicID,
						SubscriberCount: v.SubscriberCount, DurationSeconds: v.DurationSeconds}, ui.VideoCard(*v))
				}
			}
			stream.render(mineEvent{Type: "status"}, ui.MineStatusBanner(miningProgressStatus(targetTopic.Name, progress)))
		}
	}

	result, err := s.miner.RunFullPipeline(ctx, pipeline.MineRequest{
		Topic:              targetTopic,
		MaxSubs:            filter.MaxSubs,
		MinDurationSeconds: filter.MinMinutes * 60,
		MaxResults:         filter.BatchSize,
		OnProgress:         onProgress,
	})
	if err != nil {
		renderWithStatus(ui.MineStatus{
			Kind:   "error",
			Title:  fmt.Sprintf("Mining failed for %q", targetTopic.Name),
			Detail: err.Error(),
		})
		return
	}

	st := result.Stats
	// Record this mining run in search_history.
	if err := s.store.RecordSearch(r.Context(), targetTopic.Name, filter.MaxSubs, filter.MinMinutes, st.SavedCount); err != nil {
		log.Printf("RecordSearch error: %v", err)
	}

	auditModel := st.AuditModelUsed
	if auditModel == "" {
		auditModel = s.cfg.GeminiAuditModel
	}

	detail := fmt.Sprintf(
		"Pass #%d • Stage 1: %d off-platform + %d YouTube = %d unique. Stage 2: skipped %d already seen, dropped %d over %s, %d Shorts/short (< %d min), %d content farms, %d hidden → %d new shortlisted. Stage 3 (%s): audited %d (%d failed) → dropped %d AI/stock slop, %d off-topic → added %d new human-verified videos!",
		st.MinePass+1,
		st.TrackACount, st.TrackBCount, st.UniqueCandidates,
		st.DroppedAlreadySeen,
		st.DroppedOverSubs, ui.FormatSubscribers(filter.MaxSubs),
		st.DroppedTooShort, filter.MinMinutes,
		st.DroppedContentFarm, st.DroppedHidden, st.Stage2Survivors,
		auditModel, st.AuditedCount, st.AuditFailed, st.DroppedAISlop, st.DroppedOffTopic, st.SavedCount,
	)

	detail += fmt.Sprintf(" Searched %d pages; verified %d of up to %d requested results. %s", st.SearchRequests, st.SavedCount, st.TargetResults, st.StopReason)

	kind := "success"
	title := fmt.Sprintf("Added %d new verified videos for %q (Dropped %d slop, %d off-topic)", st.SavedCount, targetTopic.Name, st.DroppedAISlop, st.DroppedOffTopic)
	if st.SavedCount == 0 {
		kind = "info"
		title = fmt.Sprintf("No new human-verified videos added on Pass #%d for %q", st.MinePass+1, targetTopic.Name)
	}

	// Ensure SavedOnly is turned off so newly mined videos are visible right away.
	filter.SavedOnly = false

	renderWithStatus(ui.MineStatus{
		Kind:     kind,
		Title:    title,
		Detail:   detail,
		Warnings: st.Warnings,
	})
}

func (s *Server) parseFilter(r *http.Request) ui.FilterState {
	f := ui.FilterState{
		TopicID:    0,
		MaxSubs:    s.cfg.DefaultMaxSubs,
		MinMinutes: s.cfg.DefaultMinMinutes,
		BatchSize:  s.cfg.AuditBatchSize,
		SavedOnly:  false,
	}
	if f.BatchSize <= 0 {
		f.BatchSize = 10
	}

	if v := r.FormValue("topic_id"); v != "" {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil && id >= 0 {
			f.TopicID = id
		}
	}
	if v := r.FormValue("max_subs"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			f.MaxSubs = n
		}
	}
	if v := r.FormValue("min_minutes"); v != "" {
		if m, err := strconv.Atoi(v); err == nil && m > 0 {
			f.MinMinutes = m
		}
	}
	if v := r.FormValue("batch_size"); v != "" {
		if b, err := strconv.Atoi(v); err == nil {
			switch b {
			case 10, 15, 20:
				f.BatchSize = b
			}
		}
	}
	if v := r.FormValue("saved"); v != "" {
		f.SavedOnly = v == "true" || v == "1" || v == "on"
	}
	return f
}

func (s *Server) buildPageData(ctx context.Context, filter ui.FilterState, topicErr string, mineStatus *ui.MineStatus) (ui.PageData, error) {
	topics, err := s.store.ListTopics(ctx)
	if err != nil {
		return ui.PageData{}, err
	}

	hiddenIDs, err := s.store.HiddenChannelIDs(ctx)
	if err != nil {
		return ui.PageData{}, err
	}

	videos, err := s.store.ListVideos(ctx, db.VideoFilter{
		TopicID:            filter.TopicID,
		MaxSubs:            filter.MaxSubs,
		MinDurationSeconds: filter.MinMinutes * 60,
		SavedOnly:          filter.SavedOnly,
	})
	if err != nil {
		return ui.PageData{}, err
	}

	return ui.PageData{
		Topics:        topics,
		Videos:        videos,
		Filter:        filter,
		HiddenCount:   len(hiddenIDs),
		HasGeminiKey:  s.cfg.HasGeminiKey(),
		HasYouTubeKey: s.cfg.HasYouTubeKey(),
		TopicError:    topicErr,
		MineStatus:    mineStatus,
	}, nil
}
