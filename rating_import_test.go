package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	id3v2 "github.com/bogem/id3v2/v2"
)

func (f *syncFixture) addMP3(id string, stars, bpm int) string {
	f.t.Helper()
	name := id + ".mp3"
	f.track(id, name, "mp3", stars, "")
	filename := filepath.Join(f.root, name)
	if err := os.WriteFile(filename, []byte("audio payload"), 0644); err != nil {
		f.t.Fatal(err)
	}
	if err := writeMP3BPM(filename, &bpm, false); err != nil {
		f.t.Fatal(err)
	}
	return filename
}

func checkBPM(t *testing.T, filename, want string) {
	t.Helper()
	tag, err := id3v2.Open(filename, id3v2.Options{Parse: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tag.Close()
	if got := tag.GetTextFrame("TBPM").Text; got != want {
		t.Errorf("%s: BPM=%q, want %q", filename, got, want)
	}
}

func TestRatingImportAndRepeat(t *testing.T) {
	f := newFixture(t)
	f.cfg.importLyrionRatings = true
	f.cfg.syncLastPlayed = false
	f.cfg.playerID, f.identity = "", ""
	f.cfg.clearUnrated = true
	unplayed := f.addMP3("unplayed", 0, 42)
	existing := f.addMP3("existing", 3, 42)
	unrated := f.addMP3("unrated", 0, 42)
	f.track("opus", "other.opus", "opus", 0, "invalid play date")
	f.track("missing", "missing.flac", "flac", 0, "")
	execSQL(t, f.db, `UPDATE media_file SET missing=1 WHERE id='missing'`)
	execSQL(t, f.db, `INSERT INTO annotation(item_id,user_id,item_type,rating) VALUES
 ('unplayed','user-2','media_file',1), ('unplayed','user-1','album',2)`)
	f.lyrionRow("unplayed.mp3", nil, 70)
	f.lyrionRow("existing.mp3", syncTime, 100)
	f.lyrionRow("unrated.mp3", syncTime, 0)
	f.lyrionRow("other.opus", "bad timestamp", 10)
	f.lyrionRow("missing.flac", nil, 80)
	for i := 0; i < 2; i++ {
		if err := run(context.Background(), f.cfg); err != nil {
			t.Fatal(err)
		}
		if got := f.ratings.Load(); got != 2 || f.plays.Load() != 0 {
			t.Fatalf("run %d: ratings=%d plays=%d", i, got, f.plays.Load())
		}
		checkBPM(t, unplayed, "80")
		checkBPM(t, existing, "60")
		checkBPM(t, unrated, "")
	}
	store := navidromeStore{db: f.db, userID: f.cfg.userID}
	if got, err := store.rating(context.Background(), "opus"); err != nil || got != 1 {
		t.Errorf("opus rating=%d err=%v", got, err)
	}
}

func TestRatingDryRun(t *testing.T) {
	f := newFixture(t)
	f.cfg.syncLastPlayed = false
	f.cfg.importLyrionRatings, f.cfg.dryRun = true, true
	f.cfg.navidromeURL, f.cfg.password, f.cfg.playerID = "", "", ""
	filename := f.addMP3("track", 0, 42)
	f.lyrionRow("track.mp3", nil, 70)
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[dry-run] import Lyrion rating: track=track stars=4", "[dry-run] set BPM=80", "ratings_imported=1"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing preview %q in %s", want, logs.String())
		}
	}
	checkBPM(t, filename, "42")
	store := navidromeStore{db: f.db, userID: f.cfg.userID}
	if got, err := store.rating(context.Background(), "track"); err != nil || got != 0 || f.ratings.Load()+f.pings.Load()+f.plays.Load() != 0 {
		t.Fatalf("dry run: rating=%d err=%v", got, err)
	}
}

func TestRatingAppearingAfterScanWins(t *testing.T) {
	f := newFixture(t)
	f.cfg.importLyrionRatings = true
	filename := f.addMP3("track", 0, 42)
	f.lyrionRow("track.mp3", syncTime, 100)
	f.onPing = func() {
		if err := f.commitRating("track", 2); err != nil {
			t.Error(err)
		}
	}
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.ratings.Load() != 0 || f.plays.Load() != 1 {
		t.Fatalf("ratings=%d plays=%d", f.ratings.Load(), f.plays.Load())
	}
	checkBPM(t, filename, "40")
}

func TestPlaybackWithOptionalRatingImport(t *testing.T) {
	f := newFixture(t)
	filename := f.addMP3("track", 0, 42)
	f.lyrionRow("track.mp3", syncTime, 60)
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	checkBPM(t, filename, "42")
	if f.plays.Load() != 1 || f.ratings.Load() != 0 {
		t.Fatal("playback alone should only submit a play")
	}
	execSQL(t, f.lms, `UPDATE tracks_persistent SET lastPlayed=?`, syncTime+1)
	f.cfg.importLyrionRatings = true
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	checkBPM(t, filename, "60")
	if f.plays.Load() != 2 || f.ratings.Load() != 1 {
		t.Fatal("expected both the newer play and the Lyrion rating")
	}
}

func TestRatingWriteVerification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		committed  int
		httpStatus int
		wantBPM    string
	}{
		{"failed before commit", 0, 500, "42"},
		{"success without commit", 0, 200, "42"},
		{"failed after commit", 4, 500, "80"},
		{"user changed rating after commit", 2, 200, "40"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.importLyrionRatings, f.cfg.clearUnrated = true, true
			filename := f.addMP3("track", 0, 42)
			f.lyrionRow("track.mp3", nil, 80)
			f.onRating = func(w http.ResponseWriter, r *http.Request) bool {
				if tc.committed != 0 {
					if err := f.commitRating(r.URL.Query().Get("id"), tc.committed); err != nil {
						t.Error(err)
					}
				}
				w.WriteHeader(tc.httpStatus)
				fmt.Fprint(w, `{"subsonic-response":{"status":"ok"}}`)
				return true
			}
			err := run(context.Background(), f.cfg)
			var safety *syncSafetyError
			if (err != nil) != (tc.committed == 0) || errors.As(err, &safety) != (tc.committed == 0 && tc.httpStatus == 200) {
				t.Fatalf("unexpected result: %v", err)
			}
			if f.ratings.Load() != 1 {
				t.Fatalf("expected one rating request, got %d", f.ratings.Load())
			}
			checkBPM(t, filename, tc.wantBPM)
		})
	}
}

func TestTagFailureCanBeRepairedWithoutReimport(t *testing.T) {
	f := newFixture(t)
	f.cfg.importLyrionRatings = true
	f.track("track", "track.mp3", "mp3", 0, "")
	f.lyrionRow("track.mp3", nil, 60)
	if err := run(context.Background(), f.cfg); err == nil {
		t.Fatal("expected missing audio file to fail tagging")
	}
	filename := filepath.Join(f.root, "track.mp3")
	if err := os.WriteFile(filename, []byte("audio payload"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.ratings.Load() != 1 {
		t.Fatalf("expected only the initial rating request, got %d", f.ratings.Load())
	}
	checkBPM(t, filename, "60")
}
