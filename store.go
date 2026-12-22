package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

func openReadOnlyDB(filename string) (*sql.DB, error) {
	if filename == "" {
		return nil, fmt.Errorf("database path is required")
	}
	abs, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := url.Values{"mode": {"ro"}, "_pragma": {"query_only(1)", "busy_timeout(5000)"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open read-only database %s: %w", filename, err)
	}
	return db, nil
}

type navidromeStore struct {
	db     *sql.DB
	userID string
}

func (s navidromeStore) username(ctx context.Context) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT user_name FROM user WHERE id = ?`, s.userID).Scan(&name)
	if err != nil || name == "" {
		return "", fmt.Errorf("cannot resolve Navidrome user %q: %v", s.userID, err)
	}
	return name, nil
}

func (s navidromeStore) verifyPlayer(ctx context.Context, id string) error {
	var user, client string
	var enabled bool
	err := s.db.QueryRowContext(ctx, `SELECT user_id, client, scrobble_enabled FROM player WHERE id = ?`, id).
		Scan(&user, &client, &enabled)
	if err != nil {
		return fmt.Errorf("cannot verify sync player %q: %w", id, err)
	}
	if user != s.userID || client != syncClientName {
		return fmt.Errorf("sync player %q does not belong to the selected user and sync client", id)
	}
	if enabled {
		return fmt.Errorf("external scrobbling is enabled for sync player %q; disable it in Navidrome Players before syncing", id)
	}
	return nil
}

func (s navidromeStore) tracks(ctx context.Context, cfg options) ([]TrackRating, error) {
	q := `SELECT mf.id, CAST(l.id AS TEXT), l.path, mf.path,
 lower(COALESCE(mf.suffix, '')), COALESCE(a.rating, 0), COALESCE(mf.missing, 0),
 COALESCE(CAST(a.play_date AS TEXT), '')
 FROM media_file mf JOIN library l ON l.id = mf.library_id
 LEFT JOIN annotation a ON a.item_id = mf.id AND a.user_id = ? AND a.item_type = 'media_file'`
	if !cfg.usesLyrion() {
		q += ` WHERE lower(COALESCE(mf.suffix, '')) IN ('mp3', 'flac', 'm4a')`
	}
	q += ` ORDER BY mf.path, mf.id`
	rows, err := s.db.QueryContext(ctx, q, s.userID)
	if err != nil {
		return nil, fmt.Errorf("query Navidrome tracks: %w", err)
	}
	defer rows.Close()
	var tracks []TrackRating
	for rows.Next() {
		var tr TrackRating
		var date string
		if err := rows.Scan(&tr.MediaFileID, &tr.LibraryID, &tr.LibraryPath, &tr.TrackPath,
			&tr.Suffix, &tr.Rating, &tr.Missing, &date); err != nil {
			return nil, err
		}
		if cfg.syncLastPlayed {
			tr.LastPlayed, err = parsePlayDate(date)
			if err != nil {
				return nil, fmt.Errorf("track %s: %w", tr.MediaFileID, err)
			}
		}
		tracks = append(tracks, tr)
	}
	return tracks, rows.Err()
}

func (s navidromeStore) rating(ctx context.Context, id string) (int, error) {
	var rating int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(a.rating, 0)
 FROM media_file mf LEFT JOIN annotation a
 ON a.item_id = mf.id AND a.user_id = ? AND a.item_type = 'media_file'
 WHERE mf.id = ? AND COALESCE(mf.missing, 0) = 0`, s.userID, id).Scan(&rating)
	if err != nil {
		return 0, fmt.Errorf("read rating for %s: %w", id, err)
	}
	if rating < 0 || rating > 5 {
		return 0, fmt.Errorf("invalid Navidrome rating %d for %s", rating, id)
	}
	return rating, nil
}

// Always issue a fresh query: do not retain the initial track-list snapshot while
// the API and normal listening sessions write to the live database.
func (s navidromeStore) lastPlayed(ctx context.Context, id string) (time.Time, error) {
	var date string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(CAST(a.play_date AS TEXT), '')
 FROM media_file mf LEFT JOIN annotation a
 ON a.item_id = mf.id AND a.user_id = ? AND a.item_type = 'media_file'
 WHERE mf.id = ? AND COALESCE(mf.missing, 0) = 0`, s.userID, id).Scan(&date)
	if err != nil {
		return time.Time{}, fmt.Errorf("read last played for %s: %w", id, err)
	}
	return parsePlayDate(date)
}

func parsePlayDate(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	// SQLite has no date storage type; support the Go/SQLite representations used
	// by Navidrome, retaining offsets and subsecond precision during comparisons.
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999 -0700",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
	} {
		if ts, err := time.Parse(layout, value); err == nil {
			return ts.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid Navidrome play_date %q", value)
}
