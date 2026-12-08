package pipeline

import "slopfreetube/internal/db"

// Candidate represents a YouTube video ID discovered during Stage 1 before metadata verification.
type Candidate struct {
	VideoID         string
	DiscoverySource string // "reddit", "hackernews", "forum", "outlier"
	DiscoveryBadge  string // Human-friendly badge shown on the card
	ContextNote     string // Optional brief provenance note from Track A
}

// MineRequest defines parameters for running the discovery and filtering pipeline.
type MineRequest struct {
	Topic              db.Topic
	MaxSubs            int
	MinDurationSeconds int
	MaxResults         int
}

// MineStats tracks exact Stage 1, Stage 2, and Stage 3 funnel counts for transparency in the UI.
type MineStats struct {
	MinePass           int
	TrackACount        int
	TrackBCount        int
	UniqueCandidates   int
	DroppedAlreadySeen int
	DroppedOverSubs    int
	DroppedTooShort    int
	DroppedContentFarm int
	DroppedHidden      int
	DroppedUnavailable int
	Stage2Survivors    int
	AuditedCount       int
	DroppedAISlop      int
	DroppedOffTopic    int
	AuditFailed        int
	SavedCount         int
	DiscoveryModelUsed string
	AuditModelUsed     string
	Warnings           []string
}

// MineResult holds the surviving videos and funnel metrics from a mining run.
type MineResult struct {
	Videos []db.Video
	Stats  MineStats
}
