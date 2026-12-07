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
