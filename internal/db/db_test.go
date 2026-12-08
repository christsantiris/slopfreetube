package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestStoreTopicsVideosSaveAndHide(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer store.Close()

	// Topics must start empty (no hardcoded starter topics).
	topics, err := store.ListTopics(ctx)
	if err != nil {
		t.Fatalf("ListTopics failed: %v", err)
	}
	if len(topics) != 0 {
		t.Fatalf("expected 0 starter topics, got %d", len(topics))
	}

	// Add and de-duplicate topic.
	woodworking, err := store.AddTopic(ctx, "  Woodworking  ")
	if err != nil {
		t.Fatalf("AddTopic failed: %v", err)
	}
	if woodworking.Name != "Woodworking" {
		t.Fatalf("expected trimmed topic name, got %q", woodworking.Name)
	}
	dup, err := store.AddTopic(ctx, "woodworking")
	if err != nil || dup.ID != woodworking.ID {
		t.Fatalf("expected duplicate topic to return existing ID %d, got %d (err=%v)", woodworking.ID, dup.ID, err)
	}

	// Insert two videos with different subscriber counts and durations.
	vSmall := Video{
		ID:                "vidSmall111",
		TopicID:           woodworking.ID,
		TopicName:         woodworking.Name,
		Title:             "Hand-Cut Dovetails From Scratch",
		ChannelID:         "chanSmall",
		ChannelName:       "Benchcraft Shop",
		SubscriberCount:   12400,
		DurationSeconds:   920,
		ThumbnailURL:      "https://i.ytimg.com/vi/vidSmall111/hqdefault.jpg",
		DiscoverySource:   "reddit",
		DiscoveryBadge:    "Praised on Reddit",
		AuthenticityScore: 96,
		AuthenticityNote:  "Real shop audio, continuous hand-tool shots, natural narration.",
	}
	vBig := Video{
		ID:                "vidBig22222",
		TopicID:           woodworking.ID,
		TopicName:         woodworking.Name,
		Title:             "Giant Workshop Tour",
		ChannelID:         "chanBig",
		ChannelName:       "Mega Creator",
		SubscriberCount:   300000,
		DurationSeconds:   180,
		ThumbnailURL:      "https://i.ytimg.com/vi/vidBig22222/hqdefault.jpg",
		DiscoverySource:   "outlier",
		DiscoveryBadge:    "Small-channel outlier",
		AuthenticityScore: 80,
		AuthenticityNote:  "Human creator tour.",
	}
	if err := store.UpsertVideo(ctx, vSmall); err != nil {
		t.Fatalf("UpsertVideo vSmall failed: %v", err)
	}
	if err := store.UpsertVideo(ctx, vBig); err != nil {
		t.Fatalf("UpsertVideo vBig failed: %v", err)
	}

	// Filter by max subs 50k and min duration 5 min (300s).
	list, err := store.ListVideos(ctx, VideoFilter{
		TopicID:            woodworking.ID,
		MaxSubs:            50000,
		MinDurationSeconds: 300,
	})
	if err != nil {
		t.Fatalf("ListVideos failed: %v", err)
	}
	if len(list) != 1 || list[0].ID != vSmall.ID {
		t.Fatalf("expected only vSmall, got %+v", list)
	}

	// Save video and verify SavedOnly filter.
	saved, err := store.ToggleSavedVideo(ctx, vSmall.ID)
	if err != nil || !saved {
		t.Fatalf("expected saved=true, got %v (err=%v)", saved, err)
	}
	savedList, err := store.ListVideos(ctx, VideoFilter{SavedOnly: true})
	if err != nil || len(savedList) != 1 || !savedList[0].IsSaved {
		t.Fatalf("expected 1 saved video, got %+v (err=%v)", savedList, err)
	}

	// Hide channel and confirm video disappears from feed.
	if err := store.HideChannel(ctx, vSmall.ChannelID, vSmall.ChannelName); err != nil {
		t.Fatalf("HideChannel failed: %v", err)
	}
	afterHide, err := store.ListVideos(ctx, VideoFilter{MaxSubs: 500000})
	if err != nil {
		t.Fatalf("ListVideos after hide failed: %v", err)
	}
	for _, v := range afterHide {
		if v.ChannelID == vSmall.ChannelID {
			t.Fatalf("hidden channel %s still appeared in feed", v.ChannelID)
		}
	}

	// Delete topic cleanly.
	if err := store.DeleteTopic(ctx, woodworking.ID); err != nil {
		t.Fatalf("DeleteTopic failed: %v", err)
	}
	remaining, err := store.ListTopics(ctx)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 topics after delete, got %d (err=%v)", len(remaining), err)
	}
}

func TestWatchAndSearchHistoryResetAndFullPurge(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "history_test.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer store.Close()

	topic, err := store.AddTopic(ctx, "Travel")
	if err != nil {
		t.Fatalf("AddTopic failed: %v", err)
	}
	_ = store.IncrementTopicMinePass(ctx, topic.ID)

	vSaved := Video{
		ID: "savedVid111", TopicID: topic.ID, TopicName: topic.Name,
		Title: "Saved Travel Film", ChannelID: "ch1", ChannelName: "Nomad",
		SubscriberCount: 9000, DurationSeconds: 600, ThumbnailURL: "https://example.com/1.jpg",
		AuthenticityScore: 95, AuthenticityNote: "Human vlogger.",
	}
	vUnsaved := Video{
		ID: "unsaved2222", TopicID: topic.ID, TopicName: topic.Name,
		Title: "Unsaved Travel Film", ChannelID: "ch2", ChannelName: "Wanderer",
		SubscriberCount: 12000, DurationSeconds: 700, ThumbnailURL: "https://example.com/2.jpg",
		AuthenticityScore: 90, AuthenticityNote: "Human vlogger.",
	}
	_ = store.UpsertVideo(ctx, vSaved)
	_ = store.UpsertVideo(ctx, vUnsaved)
	_, _ = store.ToggleSavedVideo(ctx, vSaved.ID)
	_ = store.RecordRejectedVideo(ctx, "slopVid9999", "slop")
	_ = store.HideChannel(ctx, "chHidden", "Hidden Creator")

	// Record watch + search history.
	if err := store.RecordWatch(ctx, vSaved.ID, vSaved.Title, vSaved.ChannelName); err != nil {
		t.Fatalf("RecordWatch failed: %v", err)
	}
	if err := store.RecordSearch(ctx, topic.Name, 50000, 5, 2); err != nil {
		t.Fatalf("RecordSearch failed: %v", err)
	}

	// Verify watched flag appears on ListVideos.
	vids, err := store.ListVideos(ctx, VideoFilter{TopicID: topic.ID})
	if err != nil || len(vids) != 2 {
		t.Fatalf("expected 2 videos, got %d (err=%v)", len(vids), err)
	}
	foundWatched := false
	for _, v := range vids {
		if v.ID == vSaved.ID && v.IsWatched {
			foundWatched = true
		}
	}
	if !foundWatched {
		t.Fatalf("expected vSaved to have IsWatched=true")
	}

	// Reset Watch History -> clears watch_history only.
	clearedW, err := store.ClearWatchHistory(ctx)
	if err != nil || clearedW != 1 {
		t.Fatalf("ClearWatchHistory = (%d, %v), want (1, nil)", clearedW, err)
	}
	wh, _ := store.ListWatchHistory(ctx, 10)
	if len(wh) != 0 {
		t.Fatalf("expected 0 watch history rows after reset, got %d", len(wh))
	}

	// Reset Search History -> clears search_history, unsaved videos, rejected_videos, resets mine_pass,
	// while keeping Saved videos, Topics, and Hidden Channels.
	clearedS, clearedV, err := store.ClearSearchHistory(ctx)
	if err != nil || clearedS != 1 || clearedV != 1 {
		t.Fatalf("ClearSearchHistory = (%d, %d, %v), want (1, 1, nil)", clearedS, clearedV, err)
	}
	afterSearchReset, _ := store.ListVideos(ctx, VideoFilter{})
	if len(afterSearchReset) != 1 || afterSearchReset[0].ID != vSaved.ID {
		t.Fatalf("expected only saved video to remain, got %+v", afterSearchReset)
	}
	reloadedTopic, _ := store.GetTopic(ctx, topic.ID)
	if reloadedTopic.MinePass != 0 {
		t.Fatalf("expected mine_pass reset to 0, got %d", reloadedTopic.MinePass)
	}
	hiddenIDs, _ := store.HiddenChannelIDs(ctx)
	if !hiddenIDs["chHidden"] {
		t.Fatalf("expected hidden channels to survive search history reset")
	}

	// Full Purge -> wipes every table cleanly.
	if err := store.PurgeAllData(ctx); err != nil {
		t.Fatalf("PurgeAllData failed: %v", err)
	}
	topics, _ := store.ListTopics(ctx)
	vidsAfterPurge, _ := store.ListVideos(ctx, VideoFilter{})
	hiddenAfterPurge, _ := store.ListHiddenChannels(ctx)
	if len(topics) != 0 || len(vidsAfterPurge) != 0 || len(hiddenAfterPurge) != 0 {
		t.Fatalf("expected empty DB after PurgeAllData, got topics=%d vids=%d hidden=%d", len(topics), len(vidsAfterPurge), len(hiddenAfterPurge))
	}
}
