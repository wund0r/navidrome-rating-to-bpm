package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

type options struct {
	dbPath, userID                   string
	dryRun, clearUnrated, verbose    bool
	syncLastPlayed, initSyncPlayer   bool
	lyrionDB, navidromeURL, playerID string
	password                         string
	roots                            libraryRoots
}

func (o options) validate() error {
	if o.dbPath == "" || o.userID == "" {
		return fmt.Errorf("db and user-id are required")
	}
	if o.initSyncPlayer && (o.syncLastPlayed || o.dryRun) {
		return fmt.Errorf("init-sync-player cannot be combined with sync-last-played or dry-run")
	}
	if o.syncLastPlayed && (o.lyrionDB == "" || len(o.roots) == 0 || o.playerID == "") {
		return fmt.Errorf("sync-last-played requires lyrion-db, lyrion-root, and navidrome-player-id")
	}
	if o.syncLastPlayed || o.initSyncPlayer {
		if o.navidromeURL == "" {
			return fmt.Errorf("navidrome-url is required")
		}
		if !o.dryRun && o.password == "" {
			return fmt.Errorf("NAVIDROME_PASSWORD is required for the selected Navidrome user")
		}
	}
	return nil
}

func run(ctx context.Context, cfg options) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	db, err := openReadOnlyDB(cfg.dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	store := navidromeStore{db: db, userID: cfg.userID}
	var client *navidromeClient
	if cfg.syncLastPlayed || cfg.initSyncPlayer {
		username, err := store.username(ctx)
		if err != nil {
			return err
		}
		client, err = newNavidromeClient(cfg.navidromeURL, username, cfg.password, cfg.playerID)
		if err != nil {
			return err
		}
		if cfg.verbose {
			log.Printf("Navidrome account: user-id=%q username=%q server=%s", cfg.userID, username, client.base.String())
		}
		if cfg.initSyncPlayer {
			id, err := client.ping(ctx)
			if err != nil {
				return err
			}
			log.Printf("sync player ID: %s; disable external scrobbling for this player in Navidrome Players, then use -navidrome-player-id %s", id, id)
			return nil
		}
		if err := store.verifyPlayer(ctx, cfg.playerID); err != nil {
			return err
		}
	}
	tracks, err := store.tracks(ctx, cfg.syncLastPlayed)
	if err != nil {
		return err
	}
	var index map[trackKey]lyrionPlay
	keyCounts := make(map[trackKey]int)
	if cfg.syncLastPlayed {
		// Catch a mistyped library ID before any network or music-file writes.
		for id := range cfg.roots {
			var exists int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM library WHERE id = ?`, id).Scan(&exists); err != nil {
				return err
			}
			if exists != 1 {
				return fmt.Errorf("lyrion-root refers to unknown Navidrome library %q", id)
			}
		}
		index, err = loadLyrion(ctx, cfg.lyrionDB, cfg.roots)
		if err != nil {
			return err
		}
		for _, tr := range tracks {
			if key, ok := navidromeTrackKey(tr); ok && !tr.Missing {
				keyCounts[key]++
			}
		}
		if !cfg.dryRun {
			if _, err := client.ping(ctx); err != nil {
				return err
			}
			if err := store.verifyPlayer(ctx, cfg.playerID); err != nil {
				return err
			}
		}
	}
	var rated, ratingSkipped, ratingErrors, synced, syncSkipped, syncErrors int
	defer func() {
		log.Printf("done: seen=%d ratings_exported=%d ratings_skipped=%d rating_errors=%d playback_updated=%d playback_skipped=%d playback_errors=%d dry_run=%t",
			len(tracks), rated, ratingSkipped, ratingErrors, synced, syncSkipped, syncErrors, cfg.dryRun)
	}()
	for _, tr := range tracks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cfg.syncLastPlayed {
			key, valid := navidromeTrackKey(tr)
			play, found := index[key]
			if !tr.Missing && valid && found && !play.ambiguous && keyCounts[key] == 1 {
				changed, err := syncTrack(ctx, store, client, tr, play.time, cfg.dryRun)
				if err != nil {
					syncErrors++
					log.Printf("playback sync failed: track=%s: %v", tr.MediaFileID, err)
					var safety *syncSafetyError
					if errors.As(err, &safety) {
						return fmt.Errorf("stopping sync: %w", err)
					}
				} else if changed {
					synced++
				} else {
					syncSkipped++
				}
			} else {
				syncSkipped++
				if cfg.verbose {
					log.Printf("skip playback: track=%s missing=%t matched=%t ambiguous=%t", tr.MediaFileID, tr.Missing,
						valid && found, play.ambiguous || keyCounts[key] > 1)
				}
			}
		}
		changed, err := exportRating(tr, cfg.dryRun, cfg.clearUnrated, cfg.verbose)
		if err != nil {
			ratingErrors++
			log.Printf("rating export failed: track=%s: %v", tr.MediaFileID, err)
		} else if changed {
			rated++
		} else {
			ratingSkipped++
		}
	}
	if ratingErrors+syncErrors > 0 {
		return fmt.Errorf("completed with %d rating errors and %d playback errors", ratingErrors, syncErrors)
	}
	return nil
}

func syncTrack(ctx context.Context, store navidromeStore, client *navidromeClient, tr TrackRating, ts time.Time, dryRun bool) (bool, error) {
	if !ts.After(tr.LastPlayed) {
		return false, nil
	}
	current, err := store.lastPlayed(ctx, tr.MediaFileID)
	if err != nil {
		return false, err
	}
	if !ts.After(current) {
		return false, nil
	}
	if dryRun {
		log.Printf("[dry-run] last played: track=%s %s -> %s", tr.MediaFileID, dateLabel(current), dateLabel(ts))
		return true, nil
	}
	if err := store.verifyPlayer(ctx, client.playerID); err != nil {
		return false, unsafeSync(err)
	}
	submitErr := client.submit(ctx, tr.MediaFileID, ts)
	var safety *syncSafetyError
	if errors.As(submitErr, &safety) {
		return false, submitErr
	}
	// Navidrome can return status=ok even if an individual scrobble failed. A
	// response can also be lost after a successful commit. Verify both cases;
	// never automatically replay this non-idempotent request.
	after, readErr := store.lastPlayed(ctx, tr.MediaFileID)
	if readErr == nil && !after.Before(ts) {
		if submitErr != nil {
			log.Printf("playback confirmed despite API error: track=%s: %v", tr.MediaFileID, submitErr)
		}
		log.Printf("last played synced: track=%s %s -> %s", tr.MediaFileID, dateLabel(current), dateLabel(after))
		return true, nil
	}
	apiResult := "success"
	if submitErr != nil {
		apiResult = submitErr.Error()
	}
	if readErr != nil {
		return false, fmt.Errorf("last-played update not confirmed for %s: requested=%s API=%s; database read failed: %w; not retried",
			tr.MediaFileID, dateLabel(ts), apiResult, readErr)
	}
	detail := fmt.Sprintf("last-played update not confirmed for %s: before=%s requested=%s observed=%s API=%s",
		tr.MediaFileID, dateLabel(current), dateLabel(ts), dateLabel(after), apiResult)
	if submitErr == nil {
		// A successful API call plus an unchanged local view can mean we cannot
		// see the server's WAL. Stop instead of submitting the entire library
		// against a database that cannot confirm whether writes actually landed.
		return false, unsafeSync(fmt.Errorf("%s; mount the live Navidrome database directory including -wal and -shm files, "+
			"not only navidrome.db; if already mounted correctly, check Navidrome's logs for scrobble errors; not retried", detail))
	}
	return false, fmt.Errorf("%s; not retried", detail)
}

func dateLabel(ts time.Time) string {
	if ts.IsZero() {
		return "never"
	}
	return ts.UTC().Format(time.RFC3339Nano)
}
