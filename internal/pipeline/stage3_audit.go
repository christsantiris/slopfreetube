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

// SlopAuditVerdict matches the structured JSON returned by Gemini 4 Neon in Stage 3.
type SlopAuditVerdict struct {
	IsAISlop          bool     `json:"is_ai_slop"`
	AuthenticityScore int      `json:"authenticity_score"`
	OneLineReason     string   `json:"one_line_reason"`
	RedFlags          []string `json:"red_flags"`
}

// AuditBatchStats summarizes outcomes of a Stage 3 batch run.
type AuditBatchStats struct {
	AuditedCount  int
	DroppedAISlop int
	AuditFailed   int
	ModelUsed     string
	Warnings      []string
}

// SlopAuditSchema returns the strict OpenAPI schema enforced on Gemini's Stage 3 output.
func SlopAuditSchema() *genai.Schema {
	minScore := 0.0
	maxScore := 100.0
	return &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"is_ai_slop": {
				Type:        genai.TypeBoolean,
				Description: "True if this video appears to be AI-generated slop (synthetic TTS voice, repetitive AI B-roll, AI avatar, or generic LLM-scripted content farm).",
			},
			"authenticity_score": {
				Type:        genai.TypeInteger,
				Description: "Human authenticity confidence score from 0 (obvious AI slop) to 100 (unmistakably real human creator).",
				Minimum:     &minScore,
				Maximum:     &maxScore,
			},
			"one_line_reason": {
				Type:        genai.TypeString,
				Description: "A single concise sentence (max 160 chars) citing concrete visual or audio evidence for why the video is human-made or AI slop.",
			},
			"red_flags": {
				Type:        genai.TypeArray,
				Description: "List of detected AI-slop red flags (empty array if authentic human video).",
				Items: &genai.Schema{
					Type: genai.TypeString,
				},
			},
		},
		Required: []string{"is_ai_slop", "authenticity_score", "one_line_reason", "red_flags"},
	}
}

// ShouldDropAsSlop decides whether a Stage 3 verdict fails the anti-slop bar.
func ShouldDropAsSlop(v SlopAuditVerdict) bool {
	return v.IsAISlop || v.AuthenticityScore < minAuthenticityScore
}

// ParseAuditVerdict unmarshals and normalizes Gemini's structured JSON response.
func ParseAuditVerdict(raw string) (SlopAuditVerdict, error) {
	cleaned := strings.TrimSpace(raw)
	// Defensive strip if a model ever wraps JSON in markdown code fences.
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
		if v.IsAISlop {
			v.OneLineReason = "Flagged as likely AI-generated content."
		} else {
			v.OneLineReason = "Verified as authentic human-created content."
		}
	}
	return v, nil
}

// AuditShortlist runs Stage 3 multimodal video/audio audits concurrently using a bounded worker pool.
// Flagged AI slop is dropped; verified human-made videos are returned with authenticity notes attached.
func AuditShortlist(
	ctx context.Context,
	apiKey, primaryModel string,
	shortlist []db.Video,
	maxWorkers int,
) ([]db.Video, AuditBatchStats, error) {
	if len(shortlist) == 0 {
		return nil, AuditBatchStats{}, nil
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, AuditBatchStats{}, fmt.Errorf("GEMINI_API_KEY is not configured")
	}

	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		return nil, AuditBatchStats{}, fmt.Errorf("create genai audit client: %w", err)
	}

	if maxWorkers <= 0 {
		maxWorkers = 3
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

				videoCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
				verdict, usedModel, auditErr := auditSingleVideo(videoCtx, client, startModel, v)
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
					log.Printf("Stage 3 DROPPED AI slop [%s] %q (score=%d, flags=%v): %s",
						v.ID, v.Title, verdict.AuthenticityScore, verdict.RedFlags, verdict.OneLineReason)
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
	var stats AuditBatchStats
	var warnMu sync.Mutex

	for res := range results {
		if res.err != nil {
			stats.AuditFailed++
			log.Printf("Stage 3 audit failed for [%s] %q: %v", res.video.ID, res.video.Title, res.err)
			warnMu.Lock()
			if len(stats.Warnings) < 3 {
				stats.Warnings = append(stats.Warnings, fmt.Sprintf("Skipped %q during Stage 3 audit (%v)", truncateTitle(res.video.Title, 42), summarizeAuditErr(res.err)))
			}
			warnMu.Unlock()
			continue
		}

		stats.AuditedCount++
		if stats.ModelUsed == "" && res.model != "" {
			stats.ModelUsed = res.model
		}

		if !res.passed {
			stats.DroppedAISlop++
			continue
		}

		vCopy := res.video
		ordered[res.index] = &vCopy
	}

	verified := make([]db.Video, 0, len(shortlist))
	for _, v := range ordered {
		if v != nil {
			verified = append(verified, *v)
		}
	}

	return verified, stats, nil
}

func auditSingleVideo(ctx context.Context, client *genai.Client, primaryModel string, v db.Video) (SlopAuditVerdict, string, error) {
	youtubeURL := fmt.Sprintf("https://www.youtube.com/watch?v=%s", v.ID)

	clipEnd := auditClipDuration
	if v.DurationSeconds > 0 && time.Duration(v.DurationSeconds)*time.Second < clipEnd {
		clipEnd = time.Duration(v.DurationSeconds) * time.Second
	}
	fps := auditClipFPS

	prompt := fmt.Sprintf(`You are a strict anti-AI-slop auditor inspecting a YouTube video (both its visual frames AND its spoken audio).

Video Title: %q
Channel: %q (%d subscribers)

Inspect the video and audio carefully for ANY signs of AI-generated slop — be skeptical and strict:
- Faceless AI-illustrated slideshows (AI-generated cartoon/stick-figure/comic/watercolor panels with slow Ken Burns pan/zoom, typical of "The Entire History Of..." or "Why X Happened..." slop channels)
- Synthetic TTS voiceover (ElevenLabs-style overly smooth/flat cadence, unnatural rhythm, breathlessness, or robotic inflection)
- Repetitive AI-generated images/B-roll, morphing visual artifacts, or endless generic stock-footage montages
- Uncanny AI avatars or lip-synced virtual presenters
- Generic LLM-scripted dramatic prose ("Imagine stepping back...", "The air is thick, damp...", "In today's fast-paced world...", listicle filler with no original fieldwork, real footage, or human craft)

Contrast this with authentic human creators:
- Real human presenter on camera, real physical workshop/field footage, live screen recordings/coding/demonstrations, or genuine hand-drawn/bespoke human craftsmanship
- Real human voice with natural imperfections, room acoustics, genuine pauses, and authentic personal perspective

When in doubt about a faceless AI-art slideshow with smooth narration, mark is_ai_slop: true.

Return ONLY valid JSON matching the schema with:
- is_ai_slop: true if this is AI slop, an AI-art slideshow explainer, or a faceless AI-automated channel; false ONLY if clearly human-made
- authenticity_score: integer on a 0 to 100 scale (e.g., 92 for clearly human, 15 for AI slop — NEVER use a 1-10 scale; use < 65 for borderline or suspicious faceless explainers)
- one_line_reason: one sharp, concrete sentence referencing what you actually saw/heard in the video (max 150 chars)
- red_flags: array of short tags if any issues exist (e.g. "ai_cartoon_slideshow", "synthetic_tts_voice", "llm_scripted_prose", "repetitive_ai_broll"); empty array [] for clean human videos`, v.Title, v.ChannelName, v.SubscriberCount)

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
	for _, model := range modelsToTry {
		resp, err := client.Models.GenerateContent(ctx, model, contents, genConfig)
		if err != nil {
			lastErr = err
			if isModelFallbackErr(err) {
				log.Printf("Stage 3: model %q unavailable on current tier, trying fallback (%s)", model, summarizeGeminiErr(err))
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
