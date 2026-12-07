package config

import (
	"os"
	"strings"

	"github.com/joho/godotenv"
)

// Config holds runtime settings loaded from .env and environment variables.
type Config struct {
	Port                 string
	DBPath               string
	GeminiAPIKey         string
	YouTubeAPIKey        string
	GeminiDiscoveryModel string
	GeminiAuditModel     string
	DefaultMaxSubs       int
	DefaultMinMinutes    int
	AuditBatchSize       int
}

// Load reads .env (if present) and returns the application configuration.
// Real API keys are kept in memory only and never logged.
func Load() Config {
	// Ignore missing .env error so environment variables can also be provided directly.
	_ = godotenv.Load()

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}

	dbPath := strings.TrimSpace(os.Getenv("DB_PATH"))
	if dbPath == "" {
		dbPath = "slopfreetube.db"
	}

	discoveryModel := strings.TrimSpace(os.Getenv("GEMINI_DISCOVERY_MODEL"))
	if discoveryModel == "" {
		discoveryModel = "gemini-4-neon"
	}

	auditModel := strings.TrimSpace(os.Getenv("GEMINI_AUDIT_MODEL"))
	if auditModel == "" {
		auditModel = "gemini-4-neon"
	}

	return Config{
		Port:                 port,
		DBPath:               dbPath,
		GeminiAPIKey:         strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		YouTubeAPIKey:        strings.TrimSpace(os.Getenv("YOUTUBE_API_KEY")),
		GeminiDiscoveryModel: discoveryModel,
		GeminiAuditModel:     auditModel,
		DefaultMaxSubs:       50000,
		DefaultMinMinutes:    5,
		AuditBatchSize:       10,
	}
}

// HasGeminiKey reports whether a non-placeholder Gemini API key is configured.
func (c Config) HasGeminiKey() bool {
	return c.GeminiAPIKey != "" && c.GeminiAPIKey != "your_gemini_api_key_here"
}

// HasYouTubeKey reports whether a non-placeholder YouTube Data API key is configured.
func (c Config) HasYouTubeKey() bool {
	return c.YouTubeAPIKey != "" && c.YouTubeAPIKey != "your_youtube_api_key_here"
}
