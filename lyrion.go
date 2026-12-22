package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type libraryRoots map[string]string

func (r *libraryRoots) Set(value string) error {
	id, root, ok := strings.Cut(value, "=")
	if !ok || id == "" || !filepath.IsAbs(root) {
		return fmt.Errorf("expected Navidrome-library-id=/absolute/Lyrion/root")
	}
	if *r == nil {
		*r = make(libraryRoots)
	}
	if _, exists := (*r)[id]; exists {
		return fmt.Errorf("duplicate mapping for library %s", id)
	}
	(*r)[id] = filepath.Clean(root)
	return nil
}

func (r *libraryRoots) String() string {
	var pairs []string
	for id, root := range *r {
		pairs = append(pairs, id+"="+root)
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ",")
}

type trackKey struct{ libraryID, path string }
type lyrionTrack struct {
	lastPlayed time.Time
	stars      int
	ambiguous  bool
}

func relativePath(root, filename string) (string, bool) {
	if filename == "" {
		return "", false
	}
	if filepath.IsAbs(filename) {
		if !filepath.IsAbs(root) {
			return "", false
		}
		var err error
		filename, err = filepath.Rel(root, filename)
		if err != nil {
			return "", false
		}
	}
	filename = filepath.Clean(filename)
	if filename == "." || filename == ".." || strings.HasPrefix(filename, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filename, true
}

func navidromeTrackKey(tr TrackRating) (trackKey, bool) {
	rel, ok := relativePath(tr.LibraryPath, tr.TrackPath)
	return trackKey{tr.LibraryID, rel}, ok
}

func lyrionStars(raw string) int {
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 || value > 100 {
		return 0
	}
	return max(1, (value+10)/20)
}

func loadLyrion(ctx context.Context, cfg options) (map[trackKey]lyrionTrack, error) {
	db, err := openReadOnlyDB(cfg.lyrionDB)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	playColumn, ratingColumn := "NULL", "NULL"
	if cfg.syncLastPlayed {
		playColumn = "lastPlayed"
	}
	if cfg.importLyrionRatings {
		ratingColumn = "rating"
	}
	rows, err := db.QueryContext(ctx, "SELECT url, "+playColumn+", "+ratingColumn+" FROM tracks_persistent")
	if err != nil {
		return nil, fmt.Errorf("query Lyrion persist.db: %w", err)
	}
	defer rows.Close()
	index := make(map[trackKey]lyrionTrack)
	skipped := 0
	now := time.Now().Unix()
	for rows.Next() {
		var rawURL, lastPlayed, rating sql.NullString
		if err := rows.Scan(&rawURL, &lastPlayed, &rating); err != nil {
			return nil, err
		}
		u, err := url.Parse(rawURL.String)
		// url.Parse decodes Path. Do not unescape it again: %2520 is a literal
		// "%20" in a filename, not a space.
		if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" || !filepath.IsAbs(u.Path) {
			skipped++
			continue
		}
		track := lyrionTrack{stars: lyrionStars(rating.String)}
		// Future timestamps would incorrectly keep songs out of recency playlists.
		if seconds, err := strconv.ParseInt(lastPlayed.String, 10, 64); err == nil && seconds > 0 && seconds <= now {
			track.lastPlayed = time.Unix(seconds, 0).UTC()
		} else if !cfg.importLyrionRatings {
			skipped++
			continue
		}
		// With rating import enabled, even an unplayed, unrated row can make
		// another row's normalized path ambiguous.
		for libraryID, root := range cfg.roots {
			rel, ok := relativePath(root, u.Path)
			if !ok {
				continue
			}
			key := trackKey{libraryID, rel}
			_, track.ambiguous = index[key]
			index[key] = track
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	log.Printf("Lyrion: indexed=%d skipped=%d", len(index), skipped)
	return index, nil
}
