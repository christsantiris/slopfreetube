package ui

import (
	"fmt"

	"slopfreetube/internal/db"
)

// FilterState reflects the current top-bar filter selections.
type FilterState struct {
	TopicID    int64
	MaxSubs    int
	MinMinutes int
	BatchSize  int
	SavedOnly  bool
}

// MineStatus holds feedback displayed after clicking "Mine New Videos".
type MineStatus struct {
	Kind          string // "info", "success", "error"
	Title         string
	Detail        string
	Warnings      []string
	HasGeminiKey  bool
	HasYouTubeKey bool
}

// HistoryModalData bundles watch and search history for the YouTube-style Reset modal.
type HistoryModalData struct {
	WatchHistory  []db.WatchHistoryEntry
	SearchHistory []db.SearchHistoryEntry
}

// PageData bundles everything needed to render the full SlopFreeTube page or feed partial.
type PageData struct {
	Topics        []db.Topic
	Videos        []db.Video
	Filter        FilterState
	HiddenCount   int
	HasGeminiKey  bool
	HasYouTubeKey bool
	TopicError    string
	MineStatus    *MineStatus
}

// FormatSubscribers formats subscriber counts cleanly (e.g., 840, 14.2K, 250K).
func FormatSubscribers(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM subs", float64(n)/1_000_000)
	case n >= 100_000:
		return fmt.Sprintf("%dK subs", n/1000)
	case n >= 1_000:
		val := float64(n) / 1000.0
		if n%1000 == 0 {
			return fmt.Sprintf("%dK subs", n/1000)
		}
		return fmt.Sprintf("%.1fK subs", val)
	default:
		return fmt.Sprintf("%d subs", n)
	}
}

// FormatDuration formats seconds as MM:SS or H:MM:SS.
func FormatDuration(seconds int) string {
	if seconds <= 0 {
		return "0:00"
	}
	h := seconds / 3600
	m := (seconds % 3600) / 60
	s := seconds % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// DiscoveryBadgeClass returns Tailwind color classes tailored to each discovery source.
func DiscoveryBadgeClass(source string) string {
	switch source {
	case "reddit":
		return "bg-orange-500/15 text-orange-300 border-orange-500/30"
	case "hackernews":
		return "bg-amber-500/15 text-amber-300 border-amber-500/30"
	case "forum":
		return "bg-sky-500/15 text-sky-300 border-sky-500/30"
	case "outlier":
		return "bg-purple-500/15 text-purple-300 border-purple-500/30"
	default:
		return "bg-zinc-800 text-zinc-300 border-zinc-700"
	}
}

// ActiveTopicName resolves the selected topic name for display (or "All Topics").
func (p PageData) ActiveTopicName() string {
	if p.Filter.TopicID == 0 {
		return "All Topics"
	}
	for _, t := range p.Topics {
		if t.ID == p.Filter.TopicID {
			return t.Name
		}
	}
	return "All Topics"
}
