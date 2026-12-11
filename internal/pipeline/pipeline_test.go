package pipeline

import (
	"testing"
	"time"

	"slopfreetube/internal/db"
)

func TestParseISO8601Duration(t *testing.T) {
	cases := map[string]int{
		"PT45S":       45,
		"PT5M":        300,
		"PT12M34S":    754,
		"PT1H2M3S":    3723,
		"P1DT1H0M10S": 90010,
		"":            0,
		"invalid":     0,
	}
	for input, want := range cases {
		if got := ParseISO8601Duration(input); got != want {
			t.Errorf("ParseISO8601Duration(%q) = %d, want %d", input, got, want)
		}
	}
}

func TestParseTrackAResponse(t *testing.T) {
	sample := `
https://www.youtube.com/watch?v=HyznrdDSSGM | reddit | Great breadboard build in r/electronics
https://youtu.be/aircAruvnKk | hackernews | Top HN thread on visual neural networks
https://www.youtube.com/shorts/short123456 | reddit | Should be ignored because it is a Short
https://www.youtube.com/watch?v=HyznrdDSSGM | forum | Duplicate should be skipped
`
	grounding := []string{
		"https://www.youtube.com/watch?v=spUNpyF58BY&feature=share",
		"https://www.youtube.com/shorts/anotherShrt",
	}

	got := ParseTrackAResponse(sample, grounding)
	if len(got) != 3 {
		t.Fatalf("expected 3 unique non-short candidates, got %d: %+v", len(got), got)
	}
	if got[0].VideoID != "HyznrdDSSGM" || got[0].DiscoveryBadge != "Praised on Reddit" {
		t.Fatalf("unexpected candidate[0]: %+v", got[0])
	}
	if got[1].VideoID != "aircAruvnKk" || got[1].DiscoveryBadge != "Mentioned on Hacker News" {
		t.Fatalf("unexpected candidate[1]: %+v", got[1])
	}
	if got[2].VideoID != "spUNpyF58BY" || got[2].DiscoverySource != "forum" {
		t.Fatalf("unexpected candidate[2]: %+v", got[2])
	}
}

func TestIsLikelyContentFarm(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	// 1-year-old channel uploading 400 videos (>1/day) -> farm.
	if !IsLikelyContentFarm(now.AddDate(-1, 0, 0), 400, now) {
		t.Fatalf("expected daily uploader to be flagged as content farm")
	}

	// 2-year-old indie woodworking channel with 60 videos -> authentic creator.
	if IsLikelyContentFarm(now.AddDate(-2, 0, 0), 60, now) {
		t.Fatalf("expected indie weekly creator NOT to be flagged as content farm")
	}
}

func TestFilterAndRank(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	trackA := []Candidate{
		{VideoID: "vidGoodA111", DiscoverySource: "reddit", DiscoveryBadge: "Praised on Reddit", ContextNote: "r/woodworking"},
	}
	trackB := []Candidate{
		{VideoID: "vidGoodA111", DiscoverySource: "outlier", DiscoveryBadge: "Small-channel outlier"}, // dup should preserve Track A
		{VideoID: "vidGoodB222", DiscoverySource: "outlier", DiscoveryBadge: "Small-channel outlier"},
		{VideoID: "vidBig33333", DiscoverySource: "outlier", DiscoveryBadge: "Small-channel outlier"},
		{VideoID: "vidShort444", DiscoverySource: "outlier", DiscoveryBadge: "Small-channel outlier"},
		{VideoID: "vidFarm5555", DiscoverySource: "outlier", DiscoveryBadge: "Small-channel outlier"},
		{VideoID: "vidHide6666", DiscoverySource: "outlier", DiscoveryBadge: "Small-channel outlier"},
	}

	merged := DeduplicateCandidates(trackA, trackB)
	if len(merged) != 6 {
		t.Fatalf("expected 6 deduplicated candidates, got %d", len(merged))
	}

	videos := map[string]VideoMeta{
		"vidGoodA111": {ID: "vidGoodA111", Title: "Hand Planing Oak", ChannelID: "ch1", ChannelName: "Oak Shop", DurationSeconds: 900, ViewCount: 2000, LikeCount: 150, CommentCount: 40, Embeddable: true},
		"vidGoodB222": {ID: "vidGoodB222", Title: "Chisel Sharpening Guide", ChannelID: "ch2", ChannelName: "Edge Craft", DurationSeconds: 720, ViewCount: 5000, LikeCount: 500, CommentCount: 90, Embeddable: true},
		"vidBig33333": {ID: "vidBig33333", Title: "Mega Channel Build", ChannelID: "chBig", ChannelName: "Big Corp", DurationSeconds: 1200, ViewCount: 90000, LikeCount: 4000, CommentCount: 200, Embeddable: true},
		"vidShort444": {ID: "vidShort444", Title: "Quick Tip #shorts", ChannelID: "ch4", ChannelName: "Quick Craft", DurationSeconds: 180, ViewCount: 1000, LikeCount: 80, CommentCount: 5, Embeddable: true},
		"vidFarm5555": {ID: "vidFarm5555", Title: "Top 10 Tools", ChannelID: "chFarm", ChannelName: "Daily Slop AI", DurationSeconds: 600, ViewCount: 3000, LikeCount: 50, CommentCount: 3, Embeddable: true},
		"vidHide6666": {ID: "vidHide6666", Title: "Hidden Creator", ChannelID: "chHidden", ChannelName: "Blocked Guy", DurationSeconds: 800, ViewCount: 1500, LikeCount: 90, CommentCount: 12, Embeddable: true},
	}
	channels := map[string]ChannelMeta{
		"ch1":      {ID: "ch1", SubscriberCount: 12000, VideoCount: 45, PublishedAt: now.AddDate(-2, 0, 0)},
		"ch2":      {ID: "ch2", SubscriberCount: 6500, VideoCount: 22, PublishedAt: now.AddDate(-1, 0, 0)},
		"chBig":    {ID: "chBig", SubscriberCount: 250000, VideoCount: 180, PublishedAt: now.AddDate(-5, 0, 0)},
		"ch4":      {ID: "ch4", SubscriberCount: 4000, VideoCount: 15, PublishedAt: now.AddDate(-1, 0, 0)},
		"chFarm":   {ID: "chFarm", SubscriberCount: 9000, VideoCount: 500, PublishedAt: now.AddDate(-1, 0, 0)},
		"chHidden": {ID: "chHidden", SubscriberCount: 8000, VideoCount: 30, PublishedAt: now.AddDate(-2, 0, 0)},
	}
	hidden := map[string]bool{"chHidden": true}
	known := map[string]bool{}

	req := MineRequest{
		Topic:              db.Topic{ID: 1, Name: "Woodworking"},
		MaxSubs:            50000,
		MinDurationSeconds: 300,
		MaxResults:         10,
	}

	got, stats := FilterAndRank(merged, videos, channels, hidden, known, req, now)
	if len(got) != 2 {
		t.Fatalf("expected 2 survivors, got %d: %+v", len(got), got)
	}
	// Track A pick should rank #1 and retain its Reddit badge.
	if got[0].ID != "vidGoodA111" || got[0].DiscoveryBadge != "Praised on Reddit" {
		t.Fatalf("expected Track A video first with Reddit badge, got %+v", got[0])
	}
	if got[1].ID != "vidGoodB222" {
		t.Fatalf("expected Track B outlier second, got %+v", got[1])
	}
	if stats.DroppedOverSubs != 1 || stats.DroppedTooShort != 1 || stats.DroppedContentFarm != 1 || stats.DroppedHidden != 1 {
		t.Fatalf("unexpected drop stats: %+v", stats)
	}

	// Second pass with vidGoodA111 already known must skip it and still return vidGoodB222.
	known["vidGoodA111"] = true
	got2, stats2 := FilterAndRank(merged, videos, channels, hidden, known, req, now)
	if len(got2) != 1 || got2[0].ID != "vidGoodB222" || stats2.DroppedAlreadySeen != 1 {
		t.Fatalf("expected known video to be skipped before slicing, got %+v stats=%+v", got2, stats2)
	}
}

func TestRotatingSearchSpecsAreTopicNatural(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	pass0 := buildRotatingSearchSpecs("buying a business", 0, now)
	pass1 := buildRotatingSearchSpecs("buying a business", 1, now)
	pass4 := buildRotatingSearchSpecs("buying a business", 4, now)
	pass5 := buildRotatingSearchSpecs("buying a business", 5, now)

	if len(pass0) != 4 || pass0[0].query != "buying a business" || pass0[0].order != "relevance" {
		t.Fatalf("unexpected pass 0 specs: %+v", pass0)
	}
	if pass1[0].query != "buying a business" || pass1[0].publishedBefore.IsZero() {
		t.Fatalf("expected pass 1 to stay on exact topic with historical window, got %+v", pass1)
	}
	if pass4[0].query != `"buying a business"` {
		t.Fatalf("expected pass 4 to use exact quoted phrase, got %q", pass4[0].query)
	}
	for _, spec := range pass0 {
		if spec.maxResults != 50 {
			t.Fatalf("expected full search pages, got %+v", spec)
		}
	}
	if pass0[2].order != "date" || pass0[2].query != "buying a business" {
		t.Fatalf("expected fresh uploads alongside relevance searches: %+v", pass0)
	}
	pass60 := buildRotatingSearchSpecs("travel", 60, now)
	if pass60[0].order != "relevance" || !pass60[0].publishedBefore.IsZero() {
		t.Fatalf("expected repeated passes to revisit current videos: %+v", pass60)
	}
	if pass5[0].publishedBefore.IsZero() {
		t.Fatalf("expected pass 5+ to shift historical window with publishedBefore")
	}
}

func TestParseAuditVerdictAndSlopDecision(t *testing.T) {
	// Valid authentic human response wrapped in markdown fences.
	rawHuman := "```json\n{\"is_on_topic\": true, \"is_ai_slop\": false, \"authenticity_score\": 92, \"one_line_reason\": \"Real workbench camera shots and natural human narration.\", \"red_flags\": []}\n```"
	verdict, err := ParseAuditVerdict(rawHuman)
	if err != nil {
		t.Fatalf("ParseAuditVerdict failed: %v", err)
	}
	if ShouldDropAsSlop(verdict) {
		t.Fatalf("expected authentic human video NOT to be dropped: %+v", verdict)
	}
	if verdict.AuthenticityScore != 92 || verdict.OneLineReason == "" {
		t.Fatalf("unexpected human verdict: %+v", verdict)
	}

	// Off-topic human video must still be dropped.
	rawOffTopic := `{"is_on_topic": false, "is_ai_slop": false, "authenticity_score": 95, "one_line_reason": "Handheld gaming console review, unrelated to travel.", "red_flags": ["off_topic"]}`
	offTopicVerdict, err := ParseAuditVerdict(rawOffTopic)
	if err != nil || !ShouldDropAsSlop(offTopicVerdict) {
		t.Fatalf("expected off-topic video to be dropped: %+v (err=%v)", offTopicVerdict, err)
	}

	// Flagged AI slop response.
	rawSlop := `{"is_on_topic": true, "is_ai_slop": true, "authenticity_score": 18, "one_line_reason": "Flat ElevenLabs TTS narration over looping AI stock clips.", "red_flags": ["synthetic_tts_voice", "repetitive_ai_broll"]}`
	slopVerdict, err := ParseAuditVerdict(rawSlop)
	if err != nil {
		t.Fatalf("ParseAuditVerdict slop failed: %v", err)
	}
	if !ShouldDropAsSlop(slopVerdict) {
		t.Fatalf("expected AI slop video to be dropped: %+v", slopVerdict)
	}

	// Borderline score below threshold even if is_ai_slop=false should still be dropped.
	lowScore := SlopAuditVerdict{IsOnTopic: true, IsAISlop: false, AuthenticityScore: 40, OneLineReason: "Mostly stock montage."}
	if !ShouldDropAsSlop(lowScore) {
		t.Fatalf("expected score 40 to be dropped")
	}

	// Schema must require all 5 expected fields.
	schema := SlopAuditSchema()
	if len(schema.Required) != 5 {
		t.Fatalf("expected 5 required schema fields, got %v", schema.Required)
	}

	// Free-tier limit: 0, 503 overload, and 504 timeout errors must trigger automatic model fallback.
	zeroQuotaErr := &fakeErr{"Error 429, Message: Quota exceeded for metric: generate_content_free_tier_requests, limit: 0, model: gemini-4-neon"}
	if !isModelFallbackErr(zeroQuotaErr) {
		t.Fatalf("expected limit: 0 error to trigger model fallback")
	}
	overloadErr := &fakeErr{"Error 503, Message: This model is currently experiencing high demand."}
	if !isModelFallbackErr(overloadErr) {
		t.Fatalf("expected 503 overload error to trigger model fallback")
	}
	timeoutErr := &fakeErr{"Error 504, Message: Deadline expired before operation could complete., Status: DEADLINE_EXCEEDED"}
	if !isModelFallbackErr(timeoutErr) {
		t.Fatalf("expected 504 DEADLINE_EXCEEDED error to trigger model fallback")
	}

	// Non-slop 1-10 score should be normalized to 0-100 scale.
	tenOutOfTen, err := ParseAuditVerdict(`{"is_on_topic": true, "is_ai_slop": false, "authenticity_score": 9, "one_line_reason": "Authentic workshop footage.", "red_flags": []}`)
	if err != nil || tenOutOfTen.AuthenticityScore != 90 || ShouldDropAsSlop(tenOutOfTen) {
		t.Fatalf("expected 9/10 authentic score to normalize to 90 and pass, got %+v (err=%v)", tenOutOfTen, err)
	}
}

type fakeErr struct{ msg string }

func (e *fakeErr) Error() string { return e.msg }
