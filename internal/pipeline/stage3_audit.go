package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"

	"slopfreetube/internal/db"
)

const (
	// Minimum authenticity score (0-100) required to pass Stage 3 even when is_ai_slop is false.
	minAuthenticityScore = 65
	// Inspect the opening 60 seconds (full audio + 15 frames at 0.25 FPS) for fast ~3s audits.
	auditClipDuration = 60 * time.Second
	auditClipFPS      = 0.25
)

// SlopAuditVerdict matches the structured JSON returned by Gemini in Stage 3.
type SlopAuditVerdict struct {
	IsOnTopic         bool     `json:"is_on_topic"`
	IsAISlop          bool     `json:"is_ai_slop"`
	AuthenticityScore int      `json:"authenticity_score"`
	OneLineReason     string   `json:"one_line_reason"`
	RedFlags          []string `json:"red_flags"`
}

// AuditBatchStats summarizes outcomes of a Stage 3 batch run.
type AuditBatchStats struct {
	AuditedCount    int
	DroppedAISlop   int
	DroppedOffTopic int
	AuditFailed     int
	ModelUsed       string
	RejectedReasons map[string]string
	Warnings        []string
}

// SlopAuditSchema returns the strict OpenAPI schema enforced on Gemini's Stage 3 output.
func SlopAuditSchema() *genai.Schema {
	minScore := 0.0
	maxScore := 100.0
	return &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"is_on_topic": {
				Type:        genai.TypeBoolean,
				Description: "True ONLY if the video is genuinely about the requested topic (not an unrelated video matching a stray keyword).",
			},
			"is_ai_slop": {
				Type:        genai.TypeBoolean,
				Description: "True if this video is AI slop, a faceless stock/drone footage montage with polished narrator/TTS, an AI-art slideshow, or an AI content mill.",
			},
			"authenticity_score": {
				Type:        genai.TypeInteger,
				Description: "Human authenticity confidence score from 0 (obvious AI slop / faceless stock mill) to 100 (unmistakably real human creator).",
				Minimum:     &minScore,
				Maximum:     &maxScore,
			},
			"one_line_reason": {
				Type:        genai.TypeString,
				Description: "A single concise sentence (max 160 chars) citing concrete visual or audio evidence for why the video is human-made or AI slop.",
			},
			"red_flags": {
				Type:        genai.TypeArray,
				Description: "List of detected AI-slop or off-topic red flags (empty array if clean human video).",
				Items: &genai.Schema{
					Type: genai.TypeString,
				},
			},
		},
		Required: []string{"is_on_topic", "is_ai_slop", "authenticity_score", "one_line_reason", "red_flags"},
	}
}

// ShouldDropAsSlop decides whether a Stage 3 verdict fails the anti-slop or relevance bar.
func ShouldDropAsSlop(v SlopAuditVerdict) bool {
	return !v.IsOnTopic || v.IsAISlop || v.AuthenticityScore < minAuthenticityScore
}

// ParseAuditVerdict unmarshals and normalizes Gemini's structured JSON response.
func ParseAuditVerdict(raw string) (SlopAuditVerdict, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)

	var v SlopAuditVerdict
	if err := json.Unmarshal([]byte(cleaned), &v); err != nil {
		return SlopAuditVerdict{}, fmt.Errorf("parse stage 3 verdict json: %w", err)
	}

	if v.AuthenticityScore < 0 {
		v.AuthenticityScore = 0
	}
	// Some lighter models occasionally emit a 1-10 score even when asked for 0-100.
	if !v.IsAISlop && v.AuthenticityScore >= 1 && v.AuthenticityScore <= 10 {
		v.AuthenticityScore *= 10
	}
	if v.AuthenticityScore > 100 {
		v.AuthenticityScore = 100
	}
	v.OneLineReason = strings.TrimSpace(v.OneLineReason)
	if v.OneLineReason == "" {
		if !v.IsOnTopic {
			v.OneLineReason = "Off-topic for the requested interest."
		} else if v.IsAISlop {
			v.OneLineReason = "Flagged as likely AI-generated or faceless slop."
		} else {
			v.OneLineReason = "Verified as authentic human-created content."
		}
	}
	return v, nil
}

// AuditShortlist runs Stage 3 multimodal video/audio audits concurrently using a bounded worker pool.
// Flagged AI slop and off-topic videos are dropped and recorded in stats.RejectedReasons.
func AuditShortlist(
	ctx context.Context,
	apiKey, primaryModel, topicName string,
	shortlist []db.Video,
	maxWorkers int,
) ([]db.Video, AuditBatchStats, error) {
	return AuditShortlistWithProgress(ctx, apiKey, primaryModel, topicName, shortlist, maxWorkers, nil)
}

// AuditShortlistWithProgress calls onVerified as each passing audit completes,
// without waiting for slower workers. The callback runs serially on the collector.
func AuditShortlistWithProgress(
	ctx context.Context,
	apiKey, primaryModel, topicName string,
	shortlist []db.Video,
	maxWorkers int,
	onVerified func(db.Video),
) ([]db.Video, AuditBatchStats, error) {
	stats := AuditBatchStats{
		RejectedReasons: make(map[string]string),
	}
	if len(shortlist) == 0 {
		return nil, stats, nil
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, stats, fmt.Errorf("GEMINI_API_KEY is not configured")
	}

	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		return nil, stats, fmt.Errorf("create genai audit client: %w", err)
	}

	return auditVideos(ctx, primaryModel, shortlist, maxWorkers, onVerified,
		func(videoCtx context.Context, model string, video db.Video) (SlopAuditVerdict, string, error) {
			return auditSingleVideo(videoCtx, client, model, topicName, video)
		})
}

func auditVideos(
	ctx context.Context,
	primaryModel string,
	shortlist []db.Video,
	maxWorkers int,
	onVerified func(db.Video),
	audit func(context.Context, string, db.Video) (SlopAuditVerdict, string, error),
) ([]db.Video, AuditBatchStats, error) {
	stats := AuditBatchStats{RejectedReasons: make(map[string]string)}

	if maxWorkers <= 0 {
		maxWorkers = 4
	}
	if maxWorkers > len(shortlist) {
		maxWorkers = len(shortlist)
	}

	type indexedResult struct {
		index   int
		video   db.Video
		passed  bool
		verdict SlopAuditVerdict
		model   string
		err     error
	}

	jobs := make(chan int, len(shortlist))
	results := make(chan indexedResult, len(shortlist))

	var (
		wg          sync.WaitGroup
		modelMu     sync.RWMutex
		activeModel = primaryModel
	)
	for w := 0; w < maxWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				v := shortlist[idx]
				modelMu.RLock()
				startModel := activeModel
				modelMu.RUnlock()

				videoCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				verdict, usedModel, auditErr := audit(videoCtx, startModel, v)
				cancel()

				if auditErr != nil {
					results <- indexedResult{index: idx, video: v, err: auditErr}
					continue
				}

				if usedModel != "" && usedModel != startModel {
					modelMu.Lock()
					activeModel = usedModel
					modelMu.Unlock()
				}

				if ShouldDropAsSlop(verdict) {
					kind := "AI slop"
					if !verdict.IsOnTopic {
						kind = "off-topic"
					}
					log.Printf("Stage 3 DROPPED (%s) [%s] %q (score=%d, flags=%v): %s",
						kind, v.ID, v.Title, verdict.AuthenticityScore, verdict.RedFlags, verdict.OneLineReason)
					results <- indexedResult{index: idx, video: v, passed: false, verdict: verdict, model: usedModel}
					continue
				}

				v.AuthenticityScore = verdict.AuthenticityScore
				v.AuthenticityNote = verdict.OneLineReason
				if len(verdict.RedFlags) > 0 {
					v.RedFlags = strings.Join(verdict.RedFlags, ", ")
				} else {
					v.RedFlags = ""
				}
				results <- indexedResult{index: idx, video: v, passed: true, verdict: verdict, model: usedModel}
			}
		}()
	}

	for i := range shortlist {
		jobs <- i
	}
	close(jobs)

	go func() {
		wg.Wait()
		close(results)
	}()

	ordered := make([]*db.Video, len(shortlist))

	for res := range results {
		if res.err != nil {
			stats.AuditFailed++
			log.Printf("Stage 3 audit failed for [%s] %q: %v", res.video.ID, res.video.Title, res.err)
			if len(stats.Warnings) < 3 {
				stats.Warnings = append(stats.Warnings, fmt.Sprintf("Skipped %q during Stage 3 (%s)", truncateTitle(res.video.Title, 42), summarizeAuditErr(res.err)))
			}
			continue
		}

		stats.AuditedCount++
		if stats.ModelUsed == "" && res.model != "" {
			stats.ModelUsed = res.model
		}

		if !res.passed {
			if !res.verdict.IsOnTopic {
				stats.DroppedOffTopic++
				stats.RejectedReasons[res.video.ID] = "off-topic: " + res.verdict.OneLineReason
			} else {
				stats.DroppedAISlop++
				stats.RejectedReasons[res.video.ID] = "slop: " + res.verdict.OneLineReason
			}
			continue
		}

		vCopy := res.video
		ordered[res.index] = &vCopy
		if onVerified != nil {
			onVerified(vCopy)
		}
	}

	verified := make([]db.Video, 0, len(shortlist))
	for _, v := range ordered {
		if v != nil {
			verified = append(verified, *v)
		}
	}

	return verified, stats, nil
}

func auditSingleVideo(ctx context.Context, client *genai.Client, primaryModel, topicName string, v db.Video) (SlopAuditVerdict, string, error) {
	youtubeURL := fmt.Sprintf("https://www.youtube.com/watch?v=%s", v.ID)

	clipEnd := auditClipDuration
	if v.DurationSeconds > 0 && time.Duration(v.DurationSeconds)*time.Second < clipEnd {
		clipEnd = time.Duration(v.DurationSeconds) * time.Second
	}
	fps := auditClipFPS

	prompt := fmt.Sprintf(`You are a strict anti-AI-slop and faceless-content-mill auditor inspecting a YouTube video (both visual frames AND spoken audio).

Requested Topic: %q
Video Title: %q
Channel: %q (%d subscribers)

Check BOTH topic relevance AND human authenticity strictly:
1. is_on_topic: true ONLY if this video is genuinely about %q. Mark false if it is an unrelated product review, software tutorial, romance reading, or reaction video that merely matched a stray keyword.
2. is_ai_slop: mark TRUE if this video is ANY of the following:
   - Faceless stock-footage / drone-footage montage ("Living in X...", "Country X: One of the...", endless generic aerial/city B-roll with NO human creator on camera or filming firsthand) paired with a polished narrator or AI voiceover — especially on small channels (<5,000 subs)
   - Faceless AI-illustrated cartoon, stick-figure, comic, or watercolor slideshows with Ken Burns panning
   - Synthetic TTS voiceover (ElevenLabs-style overly smooth/flat cadence, unnatural pauses, robotic breathlessness)
   - Uncanny AI avatars or lip-synced virtual presenters
   - Generic LLM-scripted dramatic narration ("Imagine stepping back...", "This is where...", "In today's fast-paced world...")
3. Authentic human creator (is_ai_slop: false): a real human filming firsthand on location, appearing on camera, speaking naturally in their own imperfect human voice with real ambient/room audio, or demonstrating genuine hands-on craft.

Return ONLY valid JSON matching the schema:
- is_on_topic: boolean
- is_ai_slop: boolean
- authenticity_score: integer on a 0 to 100 scale (e.g., 92 for unmistakable real human creator, 15 for faceless stock/AI slop — NEVER use a 1-10 scale; use < 65 for borderline or suspicious faceless explainers)
- one_line_reason: one sharp, concrete sentence referencing what you actually saw/heard (max 150 chars)
- red_flags: array of short tags if any issues exist; empty array [] for clean human videos`, topicName, v.Title, v.ChannelName, v.SubscriberCount, topicName)

	contents := []*genai.Content{
		{
			Role: genai.RoleUser,
			Parts: []*genai.Part{
				{
					FileData: &genai.FileData{
						FileURI:  youtubeURL,
						MIMEType: "video/mp4",
					},
					VideoMetadata: &genai.VideoMetadata{
						StartOffset: 0,
						EndOffset:   clipEnd,
						FPS:         &fps,
					},
				},
				{
					Text: prompt,
				},
			},
		},
	}

	temp := float32(0.1)
	genConfig := &genai.GenerateContentConfig{
		ResponseMIMEType: "application/json",
		ResponseSchema:   SlopAuditSchema(),
		Temperature:      &temp,
	}

	modelsToTry := buildModelFallbackList(primaryModel)
	var lastErr error

	// Up to 2 passes so a transient 503 high-demand spike retries once cleanly after 1.5s.
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return SlopAuditVerdict{}, primaryModel, ctx.Err()
			case <-time.After(1500 * time.Millisecond):
			}
		}

		sawTransient503 := false
		for _, model := range modelsToTry {
			resp, err := client.Models.GenerateContent(ctx, model, contents, genConfig)
			if err != nil {
				lastErr = err
				if strings.Contains(strings.ToLower(err.Error()), "503") || strings.Contains(strings.ToLower(err.Error()), "high demand") {
					sawTransient503 = true
				}
				if isModelFallbackErr(err) {
					log.Printf("Stage 3: model %q unavailable, trying fallback (%s)", model, summarizeGeminiErr(err))
					continue
				}
				return SlopAuditVerdict{}, model, err
			}
			verdict, parseErr := ParseAuditVerdict(resp.Text())
			if parseErr != nil {
				return SlopAuditVerdict{}, model, parseErr
			}
			return verdict, model, nil
		}
		if !sawTransient503 {
			break
		}
	}

	return SlopAuditVerdict{}, primaryModel, fmt.Errorf("all audit models failed %v: %s", modelsToTry, summarizeGeminiErr(lastErr))
}

func truncateTitle(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen-1]) + "…"
}

func summarizeAuditErr(err error) string {
	return summarizeGeminiErr(err)
}
