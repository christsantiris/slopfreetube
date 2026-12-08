package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrEmptyTopic is returned when attempting to create a blank topic.
var ErrEmptyTopic = errors.New("topic name cannot be empty")

// Store wraps our pure-Go SQLite connection and provides typed queries.
type Store struct {
	db *sql.DB
}

// Topic represents a user-defined interest stored in SQLite.
type Topic struct {
	ID        int64
	Name      string
	MinePass  int
	CreatedAt time.Time
}

// Video represents a YouTube video shown in the SlopFreeTube grid.
type Video struct {
	ID                string
	TopicID           int64
	TopicName         string
	Title             string
	ChannelID         string
	ChannelName       string
	SubscriberCount   int
	DurationSeconds   int
	ThumbnailURL      string
	DiscoverySource   string
	DiscoveryBadge    string
	AuthenticityScore int
	AuthenticityNote  string
	RedFlags          string
	PublishedAt       string
	IsMock            bool
	IsSaved           bool
	IsWatched         bool
	CreatedAt         time.Time
}

// WatchHistoryEntry records a video opened in the inline player.
type WatchHistoryEntry struct {
	VideoID     string
	Title       string
	ChannelName string
	WatchedAt   time.Time
}

// SearchHistoryEntry records a topic mining/search run.
type SearchHistoryEntry struct {
	ID           int64
	TopicName    string
	MaxSubs      int
	MinMinutes   int
	ResultsCount int
	SearchedAt   time.Time
}

// HiddenChannel represents a creator the user chose to hide permanently.
type HiddenChannel struct {
	ChannelID   string
	ChannelName string
	HiddenAt    time.Time
}

// VideoFilter defines active filter bar criteria for querying videos.
type VideoFilter struct {
	TopicID            int64
	MaxSubs            int
	MinDurationSeconds int
	SavedOnly          bool
}

// Open connects to the SQLite database file and applies schema migrations.
func Open(path string) (*Store, error) {
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}

	// SQLite works best with a single writer connection in WAL mode.
	conn.SetMaxOpenConns(1)

	store := &Store{db: conn}
	if err := store.init(context.Background()); err != nil {
		_ = conn.Close()
		return nil, err
	}

	return store, nil
}

// Close cleanly shuts down the SQLite connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping verifies that SQLite is reachable and healthy.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) init(ctx context.Context) error {
	pragmas := []string{
		`PRAGMA foreign_keys = ON;`,
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA busy_timeout = 5000;`,
	}
	for _, p := range pragmas {
		if _, err := s.db.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("apply sqlite pragma %q: %w", p, err)
		}
	}

	schema := `
	CREATE TABLE IF NOT EXISTS topics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE,
		mine_pass INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS videos (
		id TEXT PRIMARY KEY,
		topic_id INTEGER REFERENCES topics(id) ON DELETE SET NULL,
		topic_name TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL,
		channel_id TEXT NOT NULL,
		channel_name TEXT NOT NULL,
		subscriber_count INTEGER NOT NULL DEFAULT 0,
		duration_seconds INTEGER NOT NULL DEFAULT 0,
		thumbnail_url TEXT NOT NULL,
		discovery_source TEXT NOT NULL DEFAULT '',
		discovery_badge TEXT NOT NULL DEFAULT '',
		authenticity_score INTEGER NOT NULL DEFAULT 0,
		authenticity_note TEXT NOT NULL DEFAULT '',
		red_flags TEXT NOT NULL DEFAULT '',
		published_at TEXT NOT NULL DEFAULT '',
		is_mock INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS hidden_channels (
		channel_id TEXT PRIMARY KEY,
		channel_name TEXT NOT NULL,
		hidden_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS saved_videos (
		video_id TEXT PRIMARY KEY,
		saved_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS rejected_videos (
		video_id TEXT PRIMARY KEY,
		reason TEXT NOT NULL DEFAULT '',
		rejected_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS watch_history (
		video_id TEXT PRIMARY KEY,
		title TEXT NOT NULL DEFAULT '',
		channel_name TEXT NOT NULL DEFAULT '',
		watched_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS search_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		topic_name TEXT NOT NULL,
		max_subs INTEGER NOT NULL DEFAULT 0,
		min_minutes INTEGER NOT NULL DEFAULT 5,
		results_count INTEGER NOT NULL DEFAULT 0,
		searched_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_videos_topic_id ON videos(topic_id);
	CREATE INDEX IF NOT EXISTS idx_videos_channel_id ON videos(channel_id);
	`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("create sqlite schema: %w", err)
	}
	// Migrate existing databases that were created before mine_pass was added.
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE topics ADD COLUMN mine_pass INTEGER NOT NULL DEFAULT 0`)
	return nil
}

// ListTopics returns all user-created topics ordered alphabetically.
func (s *Store) ListTopics(ctx context.Context) ([]Topic, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, mine_pass, created_at FROM topics ORDER BY name COLLATE NOCASE ASC`)
	if err != nil {
		return nil, fmt.Errorf("list topics: %w", err)
	}
	defer rows.Close()

	var topics []Topic
	for rows.Next() {
		var t Topic
		if err := rows.Scan(&t.ID, &t.Name, &t.MinePass, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan topic: %w", err)
		}
		topics = append(topics, t)
	}
	return topics, rows.Err()
}

// AddTopic inserts a new topic (or returns the existing one if it already exists).
func (s *Store) AddTopic(ctx context.Context, name string) (Topic, error) {
	clean := strings.TrimSpace(name)
	if clean == "" {
		return Topic{}, ErrEmptyTopic
	}

	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO topics (name) VALUES (?)`, clean)
	if err != nil {
		return Topic{}, fmt.Errorf("insert topic: %w", err)
	}

	var t Topic
	err = s.db.QueryRowContext(ctx, `SELECT id, name, mine_pass, created_at FROM topics WHERE name = ? COLLATE NOCASE`, clean).
		Scan(&t.ID, &t.Name, &t.MinePass, &t.CreatedAt)
	if err != nil {
		return Topic{}, fmt.Errorf("load inserted topic: %w", err)
	}
	return t, nil
}

// DeleteTopic removes a user topic by ID.
func (s *Store) DeleteTopic(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM topics WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete topic %d: %w", id, err)
	}
	return nil
}

// GetTopic returns a single topic by ID.
func (s *Store) GetTopic(ctx context.Context, id int64) (Topic, error) {
	var t Topic
	err := s.db.QueryRowContext(ctx, `SELECT id, name, mine_pass, created_at FROM topics WHERE id = ?`, id).
		Scan(&t.ID, &t.Name, &t.MinePass, &t.CreatedAt)
	if err != nil {
		return Topic{}, fmt.Errorf("get topic %d: %w", id, err)
	}
	return t, nil
}

// IncrementTopicMinePass advances a topic's rotating discovery pass counter.
func (s *Store) IncrementTopicMinePass(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE topics SET mine_pass = mine_pass + 1 WHERE id = ?`, id)
	return err
}

// RecordRejectedVideo remembers a video ID rejected by Stage 3 (AI slop or off-topic)
// so future mining runs skip it automatically without burning Gemini tokens again.
func (s *Store) RecordRejectedVideo(ctx context.Context, videoID, reason string) error {
	if strings.TrimSpace(videoID) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO rejected_videos (video_id, reason)
		VALUES (?, ?)
		ON CONFLICT(video_id) DO UPDATE SET reason = excluded.reason, rejected_at = CURRENT_TIMESTAMP
	`, videoID, reason)
	return err
}

// KnownVideoIDs returns every video ID already saved in videos OR previously rejected in Stage 3.
func (s *Store) KnownVideoIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM videos WHERE authenticity_score > 0
		UNION
		SELECT video_id FROM rejected_videos
	`)
	if err != nil {
		return nil, fmt.Errorf("list known video ids: %w", err)
	}
	defer rows.Close()

	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// UpsertVideo inserts or updates a discovered video in SQLite.
func (s *Store) UpsertVideo(ctx context.Context, v Video) error {
	var topicID any
	if v.TopicID > 0 {
		topicID = v.TopicID
	}
	isMock := 0
	if v.IsMock {
		isMock = 1
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO videos (
			id, topic_id, topic_name, title, channel_id, channel_name,
			subscriber_count, duration_seconds, thumbnail_url,
			discovery_source, discovery_badge, authenticity_score,
			authenticity_note, red_flags, published_at, is_mock
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			topic_id = COALESCE(excluded.topic_id, videos.topic_id),
			topic_name = CASE WHEN excluded.topic_name != '' THEN excluded.topic_name ELSE videos.topic_name END,
			title = excluded.title,
			channel_id = excluded.channel_id,
			channel_name = excluded.channel_name,
			subscriber_count = excluded.subscriber_count,
			duration_seconds = excluded.duration_seconds,
			thumbnail_url = excluded.thumbnail_url,
			discovery_source = excluded.discovery_source,
			discovery_badge = excluded.discovery_badge,
			authenticity_score = excluded.authenticity_score,
			authenticity_note = excluded.authenticity_note,
			red_flags = excluded.red_flags,
			published_at = excluded.published_at,
			is_mock = excluded.is_mock
	`,
		v.ID, topicID, v.TopicName, v.Title, v.ChannelID, v.ChannelName,
		v.SubscriberCount, v.DurationSeconds, v.ThumbnailURL,
		v.DiscoverySource, v.DiscoveryBadge, v.AuthenticityScore,
		v.AuthenticityNote, v.RedFlags, v.PublishedAt, isMock,
	)
	if err != nil {
		return fmt.Errorf("upsert video %q: %w", v.ID, err)
	}
	return nil
}

// CountRealVideos returns the number of Stage 3 verified non-mock videos saved in SQLite.
func (s *Store) CountRealVideos(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM videos WHERE is_mock = 0 AND authenticity_score > 0`).Scan(&count)
	return count, err
}

// DeleteVideo removes a video by ID (e.g. if a previously stored video fails Stage 3 slop audit).
func (s *Store) DeleteVideo(ctx context.Context, videoID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM videos WHERE id = ?`, videoID)
	return err
}

// PurgeUnauditedVideos removes legacy Stage 2-only rows that never passed Stage 3 multimodal audit.
func (s *Store) PurgeUnauditedVideos(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM videos WHERE is_mock = 0 AND authenticity_score <= 0`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListVideos returns Stage 3 verified videos matching the active filter while excluding hidden channels.
func (s *Store) ListVideos(ctx context.Context, f VideoFilter) ([]Video, error) {
	var where []string
	var args []any

	where = append(where, `v.authenticity_score > 0`)
	where = append(where, `v.channel_id NOT IN (SELECT channel_id FROM hidden_channels)`)

	if f.TopicID > 0 {
		where = append(where, `v.topic_id = ?`)
		args = append(args, f.TopicID)
	}
	if f.MaxSubs > 0 {
		where = append(where, `v.subscriber_count <= ?`)
		args = append(args, f.MaxSubs)
	}
	if f.MinDurationSeconds > 0 {
		where = append(where, `v.duration_seconds >= ?`)
		args = append(args, f.MinDurationSeconds)
	}
	if f.SavedOnly {
		where = append(where, `sv.video_id IS NOT NULL`)
	}

	query := `
		SELECT
			v.id, COALESCE(v.topic_id, 0), v.topic_name, v.title,
			v.channel_id, v.channel_name, v.subscriber_count, v.duration_seconds,
			v.thumbnail_url, v.discovery_source, v.discovery_badge,
			v.authenticity_score, v.authenticity_note, v.red_flags,
			v.published_at, v.is_mock,
			CASE WHEN sv.video_id IS NOT NULL THEN 1 ELSE 0 END AS is_saved,
			CASE WHEN wh.video_id IS NOT NULL THEN 1 ELSE 0 END AS is_watched,
			v.created_at
		FROM videos v
		LEFT JOIN saved_videos sv ON sv.video_id = v.id
		LEFT JOIN watch_history wh ON wh.video_id = v.id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY v.created_at DESC, v.authenticity_score DESC
	`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list videos: %w", err)
	}
	defer rows.Close()

	var videos []Video
	for rows.Next() {
		var v Video
		var isMock, isSaved, isWatched int
		if err := rows.Scan(
			&v.ID, &v.TopicID, &v.TopicName, &v.Title,
			&v.ChannelID, &v.ChannelName, &v.SubscriberCount, &v.DurationSeconds,
			&v.ThumbnailURL, &v.DiscoverySource, &v.DiscoveryBadge,
			&v.AuthenticityScore, &v.AuthenticityNote, &v.RedFlags,
			&v.PublishedAt, &isMock, &isSaved, &isWatched, &v.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan video: %w", err)
		}
		v.IsMock = isMock == 1
		v.IsSaved = isSaved == 1
		v.IsWatched = isWatched == 1
		videos = append(videos, v)
	}
	return videos, rows.Err()
}

// GetVideo looks up a single video by YouTube ID.
func (s *Store) GetVideo(ctx context.Context, videoID string) (Video, error) {
	var v Video
	var isMock, isSaved, isWatched int
	err := s.db.QueryRowContext(ctx, `
		SELECT
			v.id, COALESCE(v.topic_id, 0), v.topic_name, v.title,
			v.channel_id, v.channel_name, v.subscriber_count, v.duration_seconds,
			v.thumbnail_url, v.discovery_source, v.discovery_badge,
			v.authenticity_score, v.authenticity_note, v.red_flags,
			v.published_at, v.is_mock,
			CASE WHEN sv.video_id IS NOT NULL THEN 1 ELSE 0 END AS is_saved,
			CASE WHEN wh.video_id IS NOT NULL THEN 1 ELSE 0 END AS is_watched,
			v.created_at
		FROM videos v
		LEFT JOIN saved_videos sv ON sv.video_id = v.id
		LEFT JOIN watch_history wh ON wh.video_id = v.id
		WHERE v.id = ?
	`, videoID).Scan(
		&v.ID, &v.TopicID, &v.TopicName, &v.Title,
		&v.ChannelID, &v.ChannelName, &v.SubscriberCount, &v.DurationSeconds,
		&v.ThumbnailURL, &v.DiscoverySource, &v.DiscoveryBadge,
		&v.AuthenticityScore, &v.AuthenticityNote, &v.RedFlags,
		&v.PublishedAt, &isMock, &isSaved, &isWatched, &v.CreatedAt,
	)
	if err != nil {
		return Video{}, err
	}
	v.IsMock = isMock == 1
	v.IsSaved = isSaved == 1
	v.IsWatched = isWatched == 1
	return v, nil
}

// ToggleSavedVideo adds or removes a video ID in saved_videos and returns the new state.
func (s *Store) ToggleSavedVideo(ctx context.Context, videoID string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM saved_videos WHERE video_id = ?`, videoID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check saved video: %w", err)
	}

	if exists > 0 {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM saved_videos WHERE video_id = ?`, videoID); err != nil {
			return false, fmt.Errorf("unsave video: %w", err)
		}
		return false, nil
	}

	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO saved_videos (video_id) VALUES (?)`, videoID); err != nil {
		return false, fmt.Errorf("save video: %w", err)
	}
	return true, nil
}

// SavedVideoIDs returns a lookup map of all saved video IDs.
func (s *Store) SavedVideoIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT video_id FROM saved_videos`)
	if err != nil {
		return nil, fmt.Errorf("list saved video ids: %w", err)
	}
	defer rows.Close()

	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// HideChannel adds a channel to hidden_channels so its videos never appear again.
func (s *Store) HideChannel(ctx context.Context, channelID, channelName string) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("channel_id is required")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO hidden_channels (channel_id, channel_name)
		VALUES (?, ?)
		ON CONFLICT(channel_id) DO UPDATE SET channel_name = excluded.channel_name
	`, channelID, channelName)
	if err != nil {
		return fmt.Errorf("hide channel %q: %w", channelID, err)
	}
	return nil
}

// UnhideChannel restores a previously hidden channel.
func (s *Store) UnhideChannel(ctx context.Context, channelID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM hidden_channels WHERE channel_id = ?`, channelID)
	if err != nil {
		return fmt.Errorf("unhide channel %q: %w", channelID, err)
	}
	return nil
}

// ListHiddenChannels returns all hidden channels ordered most-recently hidden first.
func (s *Store) ListHiddenChannels(ctx context.Context) ([]HiddenChannel, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT channel_id, channel_name, hidden_at FROM hidden_channels ORDER BY hidden_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("list hidden channels: %w", err)
	}
	defer rows.Close()

	var hidden []HiddenChannel
	for rows.Next() {
		var h HiddenChannel
		if err := rows.Scan(&h.ChannelID, &h.ChannelName, &h.HiddenAt); err != nil {
			return nil, err
		}
		hidden = append(hidden, h)
	}
	return hidden, rows.Err()
}

// HiddenChannelIDs returns a lookup map of all hidden channel IDs.
func (s *Store) HiddenChannelIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT channel_id FROM hidden_channels`)
	if err != nil {
		return nil, fmt.Errorf("list hidden channel ids: %w", err)
	}
	defer rows.Close()

	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// RecordWatch logs that the user opened a video in the inline player.
func (s *Store) RecordWatch(ctx context.Context, videoID, title, channelName string) error {
	if strings.TrimSpace(videoID) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO watch_history (video_id, title, channel_name, watched_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(video_id) DO UPDATE SET
			title = excluded.title,
			channel_name = excluded.channel_name,
			watched_at = CURRENT_TIMESTAMP
	`, videoID, title, channelName)
	if err != nil {
		return fmt.Errorf("record watch %q: %w", videoID, err)
	}
	return nil
}

// ListWatchHistory returns the most recently watched videos (up to limit).
func (s *Store) ListWatchHistory(ctx context.Context, limit int) ([]WatchHistoryEntry, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT video_id, title, channel_name, watched_at
		FROM watch_history
		ORDER BY watched_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list watch history: %w", err)
	}
	defer rows.Close()

	var entries []WatchHistoryEntry
	for rows.Next() {
		var e WatchHistoryEntry
		if err := rows.Scan(&e.VideoID, &e.Title, &e.ChannelName, &e.WatchedAt); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// ClearWatchHistory wipes all entries from watch_history.
func (s *Store) ClearWatchHistory(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM watch_history`)
	if err != nil {
		return 0, fmt.Errorf("clear watch history: %w", err)
	}
	return res.RowsAffected()
}

// RecordSearch logs a topic mining/search run in search_history.
func (s *Store) RecordSearch(ctx context.Context, topicName string, maxSubs, minMinutes, resultsCount int) error {
	clean := strings.TrimSpace(topicName)
	if clean == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO search_history (topic_name, max_subs, min_minutes, results_count)
		VALUES (?, ?, ?, ?)
	`, clean, maxSubs, minMinutes, resultsCount)
	if err != nil {
		return fmt.Errorf("record search %q: %w", clean, err)
	}
	return nil
}

// ListSearchHistory returns recent topic searches ordered newest first.
func (s *Store) ListSearchHistory(ctx context.Context, limit int) ([]SearchHistoryEntry, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, topic_name, max_subs, min_minutes, results_count, searched_at
		FROM search_history
		ORDER BY searched_at DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list search history: %w", err)
	}
	defer rows.Close()

	var entries []SearchHistoryEntry
	for rows.Next() {
		var e SearchHistoryEntry
		if err := rows.Scan(&e.ID, &e.TopicName, &e.MaxSubs, &e.MinMinutes, &e.ResultsCount, &e.SearchedAt); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// ClearSearchHistory clears search_history, purges unsaved discovered videos and rejected cache,
// and resets topic mine_pass counters to 0 while preserving Topics, Saved videos, and Hidden Channels.
func (s *Store) ClearSearchHistory(ctx context.Context) (searchesCleared int64, videosCleared int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin clear search tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res1, err := tx.ExecContext(ctx, `DELETE FROM search_history`)
	if err != nil {
		return 0, 0, fmt.Errorf("delete search history: %w", err)
	}
	searchesCleared, _ = res1.RowsAffected()

	res2, err := tx.ExecContext(ctx, `DELETE FROM videos WHERE id NOT IN (SELECT video_id FROM saved_videos)`)
	if err != nil {
		return 0, 0, fmt.Errorf("delete unsaved discovered videos: %w", err)
	}
	videosCleared, _ = res2.RowsAffected()

	if _, err := tx.ExecContext(ctx, `DELETE FROM rejected_videos`); err != nil {
		return 0, 0, fmt.Errorf("delete rejected videos: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE topics SET mine_pass = 0`); err != nil {
		return 0, 0, fmt.Errorf("reset topic mine_pass: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit clear search tx: %w", err)
	}
	return searchesCleared, videosCleared, nil
}

// PurgeAllData performs a full database reset across every table.
func (s *Store) PurgeAllData(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin purge tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tables := []string{
		"watch_history",
		"search_history",
		"rejected_videos",
		"saved_videos",
		"videos",
		"topics",
		"hidden_channels",
	}
	for _, tbl := range tables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			return fmt.Errorf("purge table %s: %w", tbl, err)
		}
	}

	return tx.Commit()
}
