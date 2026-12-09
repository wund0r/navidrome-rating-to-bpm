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
type lyrionPlay struct {
	time      time.Time
	ambiguous bool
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

func loadLyrion(ctx context.Context, filename string, roots libraryRoots) (map[trackKey]lyrionPlay, error) {
	db, err := openReadOnlyDB(filename)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT url, CAST(lastPlayed AS TEXT) FROM tracks_persistent`)
	if err != nil {
		return nil, fmt.Errorf("query Lyrion persist.db: %w", err)
	}
	defer rows.Close()
	index := make(map[trackKey]lyrionPlay)
	skipped := 0
	for rows.Next() {
		var rawURL string
		var lastPlayed sql.NullString
		if err := rows.Scan(&rawURL, &lastPlayed); err != nil {
			return nil, err
		}
		u, err := url.Parse(rawURL)
		// url.Parse decodes Path. Do not unescape it again: %2520 is a literal
		// "%20" in a filename, not a space.
		if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" || !filepath.IsAbs(u.Path) {
			skipped++
			continue
		}
		seconds, err := strconv.ParseInt(lastPlayed.String, 10, 64)
		// Future timestamps would incorrectly keep songs out of recency playlists.
		if err != nil || seconds <= 0 || seconds > time.Now().Unix() {
			skipped++
			continue
		}
		for libraryID, root := range roots {
			rel, ok := relativePath(root, u.Path)
			if !ok {
				continue
			}
			key := trackKey{libraryID, rel}
			_, duplicate := index[key]
			index[key] = lyrionPlay{time: time.Unix(seconds, 0).UTC(), ambiguous: duplicate}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	log.Printf("Lyrion: indexed=%d skipped_invalid_or_unplayed=%d", len(index), skipped)
	return index, nil
}
