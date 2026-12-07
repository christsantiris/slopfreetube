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

	"slopfreetube/internal/config"
	"slopfreetube/internal/db"
	"slopfreetube/internal/pipeline"
	"slopfreetube/internal/ui"
)

// Server wires HTTP routes, SQLite persistence, and templ/HTMX UI rendering.
type Server struct {
	cfg       config.Config
	store     *db.Store
	miner     *pipeline.Miner
	staticDir string
	mux       *http.ServeMux
}

// NewServer constructs the HTTP router and registers all SlopFreeTube endpoints.
func NewServer(cfg config.Config, store *db.Store, staticDir string) *Server {
	s := &Server{
		cfg:       cfg,
		store:     store,
		miner:     pipeline.NewMiner(cfg, store),
		staticDir: staticDir,
		mux:       http.NewServeMux(),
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
		// Fall back to temporary preview mock videos during the UI shell milestone.
		savedIDs, _ := s.store.SavedVideoIDs(r.Context())
		found := false
		for _, mv := range mockPreviewVideos() {
			if mv.ID == videoID {
				mv.IsSaved = savedIDs[mv.ID]
				video = mv
				found = true
				break
			}
		}
		if !found {
			http.Error(w, "video not found", http.StatusNotFound)
			return
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ui.PlayerModal(video).Render(r.Context(), w)
}

func (s *Server) handleMine(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	filter := s.parseFilter(r)

	renderWithStatus := func(status ui.MineStatus) {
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

	result, err := s.miner.RunStage1And2(r.Context(), pipeline.MineRequest{
		Topic:              targetTopic,
		MaxSubs:            filter.MaxSubs,
		MinDurationSeconds: filter.MinMinutes * 60,
		MaxResults:         15,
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
	modelNote := ""
	if st.DiscoveryModelUsed != "" {
		modelNote = fmt.Sprintf(" (Gemini model: %s)", st.DiscoveryModelUsed)
	}

	detail := fmt.Sprintf(
		"Stage 1 found %d off-platform links (Track A%s) + %d YouTube candidates (Track B) = %d unique. Stage 2 dropped %d over %s, %d Shorts/too short (< %d min), %d content farms, %d hidden channels, and %d unavailable. Saved %d real videos to SQLite!",
		st.TrackACount, modelNote, st.TrackBCount, st.UniqueCandidates,
		st.DroppedOverSubs, ui.FormatSubscribers(filter.MaxSubs),
		st.DroppedTooShort, filter.MinMinutes,
		st.DroppedContentFarm, st.DroppedHidden, st.DroppedUnavailable,
		st.SavedCount,
	)

	kind := "success"
	title := fmt.Sprintf("Mined %d videos for %q (Stage 1 & 2 complete)", st.SavedCount, targetTopic.Name)
	if st.SavedCount == 0 {
		kind = "info"
		title = fmt.Sprintf("No new videos survived Stage 2 filters for %q", targetTopic.Name)
		detail += " Try raising Max Subscribers slightly or broadening your topic wording."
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
		SavedOnly:  false,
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

	realCount, err := s.store.CountRealVideos(ctx)
	if err != nil {
		return ui.PageData{}, err
	}

	var videos []db.Video
	usingMock := false

	if realCount > 0 {
		videos, err = s.store.ListVideos(ctx, db.VideoFilter{
			TopicID:            filter.TopicID,
			MaxSubs:            filter.MaxSubs,
			MinDurationSeconds: filter.MinMinutes * 60,
			SavedOnly:          filter.SavedOnly,
		})
		if err != nil {
			return ui.PageData{}, err
		}
	} else {
		usingMock = true
		savedIDs, err := s.store.SavedVideoIDs(ctx)
		if err != nil {
			return ui.PageData{}, err
		}
		minSec := filter.MinMinutes * 60
		for _, mv := range mockPreviewVideos() {
			if hiddenIDs[mv.ChannelID] {
				continue
			}
			if mv.SubscriberCount > filter.MaxSubs {
				continue
			}
			if mv.DurationSeconds < minSec {
				continue
			}
			mv.IsSaved = savedIDs[mv.ID]
			if filter.SavedOnly && !mv.IsSaved {
				continue
			}
			videos = append(videos, mv)
		}
	}

	return ui.PageData{
		Topics:        topics,
		Videos:        videos,
		Filter:        filter,
		HiddenCount:   len(hiddenIDs),
		UsingMockData: usingMock,
		HasGeminiKey:  s.cfg.HasGeminiKey(),
		HasYouTubeKey: s.cfg.HasYouTubeKey(),
		TopicError:    topicErr,
		MineStatus:    mineStatus,
	}, nil
}
