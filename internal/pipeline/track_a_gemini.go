package pipeline

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"

	"google.golang.org/genai"
)

var (
	// Matches standard YouTube watch URLs and youtu.be short links, capturing the 11-char video ID.
	// Deliberately does NOT match youtube.com/shorts/ URLs.
	ytWatchRegex = regexp.MustCompile(`(?:https?://)?(?:www\.|m\.)?youtube\.com/watch\?(?:[^\s"'<>]*&)?v=([A-Za-z0-9_-]{11})\b`)
	ytShortRegex = regexp.MustCompile(`(?:https?://)?youtu\.be/([A-Za-z0-9_-]{11})\b`)
)

// DiscoverOffPlatform runs Stage 1 Track A:
// Uses Gemini with Google Search grounding to find YouTube videos actively recommended
// by real humans on niche subreddits, Hacker News, specialist forums, and indie blogs.
func DiscoverOffPlatform(ctx context.Context, apiKey, primaryModel, topic string) ([]Candidate, string, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, "", fmt.Errorf("GEMINI_API_KEY is not configured")
	}

	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		return nil, "", fmt.Errorf("create genai client: %w", err)
	}

	prompt := fmt.Sprintf(`Search Reddit, Hacker News, specialist enthusiast forums, and independent blogs for specific YouTube video links that real people recommend for the topic: %q.

Rules:
1. Focus on smaller, independent, human-made channels (avoid huge mainstream channels, corporate media, and AI-generated content).
2. Focus on full-length videos (at least 5 minutes long). NEVER include YouTube Shorts (/shorts/).
3. Only include REAL youtube.com/watch?v=... or youtu.be/... links that you actually found via Google Search. Do NOT invent or guess video IDs.
4. Return up to 15 results, one per line, in this exact format:
URL | SOURCE | BRIEF_REASON
Where SOURCE is one of: reddit, hackernews, forum, blog
Example:
https://www.youtube.com/watch?v=dQw4w9WgXcQ | reddit | Recommended in r/woodworking for detailed hand-tool joinery walkthrough`, topic)

	genConfig := &genai.GenerateContentConfig{
		Tools: []*genai.Tool{
			{GoogleSearch: &genai.GoogleSearch{}},
		},
	}

	modelsToTry := buildModelFallbackList(primaryModel)
	var resp *genai.GenerateContentResponse
	var usedModel string
	var lastErr error

	for _, model := range modelsToTry {
		resp, err = client.Models.GenerateContent(ctx, model, genai.Text(prompt), genConfig)
		if err == nil {
			usedModel = model
			break
		}
		lastErr = err
		if isModelFallbackErr(err) {
			log.Printf("Track A: model %q unavailable on current tier, trying fallback (%s)", model, summarizeGeminiErr(err))
			continue
		}
		return nil, model, fmt.Errorf("gemini search grounding (%s): %s", model, summarizeGeminiErr(err))
	}

	if resp == nil {
		return nil, primaryModel, fmt.Errorf("gemini search grounding unavailable across %v: %s", modelsToTry, summarizeGeminiErr(lastErr))
	}

	var groundingURIs []string
	if len(resp.Candidates) > 0 && resp.Candidates[0].GroundingMetadata != nil {
		for _, chunk := range resp.Candidates[0].GroundingMetadata.GroundingChunks {
			if chunk.Web != nil && chunk.Web.URI != "" {
				groundingURIs = append(groundingURIs, chunk.Web.URI)
			}
		}
	}

	candidates := ParseTrackAResponse(resp.Text(), groundingURIs)
	return candidates, usedModel, nil
}

// ParseTrackAResponse extracts deduplicated YouTube video candidates and community
// badges from Gemini's grounded response text and grounding chunk URIs.
func ParseTrackAResponse(text string, groundingURIs []string) []Candidate {
	seen := make(map[string]bool)
	var results []Candidate

	addCandidate := func(videoID, sourceRaw, note string) {
		if videoID == "" || seen[videoID] {
			return
		}
		seen[videoID] = true
		source, badge := normalizeCommunitySource(sourceRaw)
		results = append(results, Candidate{
			VideoID:         videoID,
			DiscoverySource: source,
			DiscoveryBadge:  badge,
			ContextNote:     strings.TrimSpace(note),
		})
	}

	// First pass: parse structured "URL | SOURCE | REASON" lines (or markdown bullets containing URLs).
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Skip explicit Shorts URLs.
		if strings.Contains(strings.ToLower(trimmed), "youtube.com/shorts/") {
			continue
		}

		ids := ExtractYouTubeIDsFromText(trimmed)
		if len(ids) == 0 {
			continue
		}

		sourceRaw := inferSourceFromLine(trimmed)
		note := ""
		parts := strings.Split(trimmed, "|")
		if len(parts) >= 2 {
			sourceRaw = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			note = strings.TrimSpace(strings.Join(parts[2:], " "))
		}

		for _, id := range ids {
			addCandidate(id, sourceRaw, note)
		}
	}

	// Second pass: also harvest any direct YouTube watch links present in GroundingChunks URIs.
	for _, uri := range groundingURIs {
		if strings.Contains(strings.ToLower(uri), "youtube.com/shorts/") {
			continue
		}
		for _, id := range ExtractYouTubeIDsFromText(uri) {
			addCandidate(id, "forum", "Found via Google Search grounding")
		}
	}

	return results
}

// ExtractYouTubeIDsFromText extracts unique 11-character YouTube video IDs from
// standard watch URLs and youtu.be links, excluding YouTube Shorts.
func ExtractYouTubeIDsFromText(text string) []string {
	seen := make(map[string]bool)
	var ids []string

	for _, match := range ytWatchRegex.FindAllStringSubmatch(text, -1) {
		if len(match) > 1 && !seen[match[1]] {
			seen[match[1]] = true
			ids = append(ids, match[1])
		}
	}
	for _, match := range ytShortRegex.FindAllStringSubmatch(text, -1) {
		if len(match) > 1 && !seen[match[1]] {
			seen[match[1]] = true
			ids = append(ids, match[1])
		}
	}
	return ids
}

func inferSourceFromLine(line string) string {
	lower := strings.ToLower(line)
	switch {
	case strings.Contains(lower, "reddit") || strings.Contains(lower, "r/"):
		return "reddit"
	case strings.Contains(lower, "hacker news") || strings.Contains(lower, "ycombinator") || strings.Contains(lower, "hn"):
		return "hackernews"
	case strings.Contains(lower, "blog") || strings.Contains(lower, "forum"):
		return "forum"
	default:
		return "forum"
	}
}

func normalizeCommunitySource(raw string) (source, badge string) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(lower, "reddit"):
		return "reddit", "Praised on Reddit"
	case strings.Contains(lower, "hacker") || lower == "hn":
		return "hackernews", "Mentioned on Hacker News"
	case strings.Contains(lower, "blog"):
		return "forum", "Featured on indie blog"
	case strings.Contains(lower, "forum"):
		return "forum", "Indie forum pick"
	default:
		return "forum", "Community recommended"
	}
}

func buildModelFallbackList(primary string) []string {
	candidates := []string{
		strings.TrimSpace(primary),
		"gemini-4-neon",
		"gemini-3.5-flash-lite",
		"gemini-4-hydrogen",
	}
	seen := make(map[string]bool)
	var out []string
	for _, m := range candidates {
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

// isModelFallbackErr returns true when a model is unavailable, deprecated, timed out (504),
// transiently overloaded (503), or out of free-tier quota (429 / limit: 0).
func isModelFallbackErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "404") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "is not supported") ||
		strings.Contains(msg, "limit: 0") ||
		strings.Contains(msg, "429") ||
		strings.Contains(msg, "resource_exhausted") ||
		strings.Contains(msg, "503") ||
		strings.Contains(msg, "unavailable") ||
		strings.Contains(msg, "high demand") ||
		strings.Contains(msg, "504") ||
		strings.Contains(msg, "deadline_exceeded") ||
		strings.Contains(msg, "deprecated")
}

// summarizeGeminiErr condenses verbose Google API error payloads into a concise human-readable line.
func summarizeGeminiErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "limit: 0"):
		return "Free Tier quota is 0 for this model (requires paid tier or a Free-Tier-enabled model)"
	case strings.Contains(lower, "429") || strings.Contains(lower, "resource_exhausted"):
		return "Rate limit or daily quota reached (HTTP 429) — try again in a minute or check AI Studio rate limits"
	case strings.Contains(lower, "403") || strings.Contains(lower, "permission_denied"):
		return "API key permission denied (HTTP 403)"
	case strings.Contains(lower, "404") || strings.Contains(lower, "not found"):
		return "Model not available on this API key (HTTP 404)"
	default:
		if len(msg) > 140 {
			return msg[:140] + "…"
		}
		return msg
	}
}
