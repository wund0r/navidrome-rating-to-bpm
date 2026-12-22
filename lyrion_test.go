package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLyrionPathsAndTimestamps(t *testing.T) {
	f := newFixture(t)
	f.cfg.roots["2"] = "/other"
	cases := []struct {
		url  string
		time any
	}{
		{"file:///lms/music/Album/A%20%2B%20B.flac", syncTime},
		{"file:///lms/music/literal%2520name.mp3", syncTime},
		{"file://localhost/lms/music/%D0%BF%D0%B5%D1%81%D0%BC%D0%B0.mp3", syncTime},
		{"file:///other/song.mp3", syncTime},
		{"file:///lms/musicology/outside.mp3", syncTime},
		{"file:///lms/music/../outside.mp3", syncTime},
		{"https://example.com/song.mp3", syncTime},
		{"file://remote/lms/music/song.mp3", syncTime},
		{"file:///lms/music/invalid.mp3", "not a timestamp"},
		{"file:///lms/music/unplayed.mp3", nil},
		{"file:///lms/music/zero.mp3", 0},
		{"file:///lms/music/negative.mp3", -1},
		{"file:///lms/music/future.mp3", time.Now().Add(time.Hour).Unix()},
		{"file:///lms/music/broken%xx.mp3", syncTime},
	}
	for _, tc := range cases {
		execSQL(t, f.lms, `INSERT INTO tracks_persistent(url,lastPlayed) VALUES (?, ?)`, tc.url, tc.time)
	}
	index, err := loadLyrion(context.Background(), f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := []trackKey{{"1", "Album/A + B.flac"}, {"1", "literal%20name.mp3"}, {"1", "песма.mp3"}, {"2", "song.mp3"}}
	if len(index) != len(want) {
		t.Fatalf("got %d indexed paths, want %d: %v", len(index), len(want), index)
	}
	for _, key := range want {
		if play, ok := index[key]; !ok || play.lastPlayed.Unix() != syncTime || play.ambiguous {
			t.Errorf("incorrect match for %v: %+v", key, play)
		}
	}
}

func TestLyrionRatingConversion(t *testing.T) {
	for raw, want := range map[string]int{
		"": 0, "0": 0, "-1": 0, "101": 0, "bad": 0, "1.5": 0,
		"1": 1, "10": 1, "20": 1, "29": 1, "30": 2, "40": 2,
		"50": 3, "60": 3, "70": 4, "80": 4, "90": 5, "100": 5,
	} {
		if got := lyrionStars(raw); got != want {
			t.Errorf("Lyrion rating %q gave %d stars, want %d", raw, got, want)
		}
	}
}

func TestLibraryRootMappings(t *testing.T) {
	var roots libraryRoots
	for _, value := range []string{"1=/music/", "2=/other=music"} {
		if err := roots.Set(value); err != nil {
			t.Fatal(err)
		}
	}
	for _, value := range []string{"1=/duplicate", "3=relative", "=/music", "invalid"} {
		if err := roots.Set(value); err == nil {
			t.Errorf("accepted invalid mapping %q", value)
		}
	}
	if roots["1"] != "/music" || roots["2"] != "/other=music" {
		t.Fatal(roots)
	}
	for _, name := range []string{"", "..", "../outside.mp3", "/outside/song.mp3", "/music"} {
		if _, ok := relativePath("/music", name); ok {
			t.Errorf("accepted out-of-library path %q", name)
		}
	}
	for _, name := range []string{"album/song.mp3", "/music/album/song.mp3"} {
		if rel, ok := relativePath("/music", name); !ok || rel != "album/song.mp3" {
			t.Errorf("incorrect relative path: %q %t", rel, ok)
		}
	}
}

func TestPlayDateFormats(t *testing.T) {
	want := time.Date(2025, 3, 1, 12, 0, 0, 123456789, time.UTC)
	for _, value := range []string{
		"2025-03-01T12:00:00.123456789Z",
		"2025-03-01 12:00:00.123456789+00:00",
		"2025-03-01 12:00:00.123456789 +0000 UTC",
		"2025-03-01 13:00:00.123456789+01:00",
		"2025-03-01T13:00:00.123456789+01:00",
		"2025-03-01 12:00:00.123456789",
	} {
		got, err := parsePlayDate(value)
		if err != nil || !got.Equal(want) {
			t.Errorf("%q: got %s err=%v", value, got, err)
		}
	}
	for _, value := range []string{"", "0001-01-01T00:00:00Z"} {
		if got, err := parsePlayDate(value); err != nil || !got.IsZero() {
			t.Errorf("expected never-played for %q", value)
		}
	}
	if _, err := parsePlayDate("broken date"); err == nil {
		t.Fatal("invalid timestamp accepted")
	}
}

func TestReadOnlyConnectionsSeeWALUpdates(t *testing.T) {
	f := newFixture(t)
	f.track("track", "track.mp3", "mp3", 0, dateAt(syncTime))
	db, err := openReadOnlyDB(f.cfg.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := navidromeStore{db: db, userID: f.cfg.userID}
	first, err := store.lastPlayed(context.Background(), "track")
	if err != nil || first.Unix() != syncTime {
		t.Fatalf("initial WAL read: %v %v", first, err)
	}
	execSQL(t, f.db, `UPDATE annotation SET play_date=? WHERE item_id='track'`, dateAt(syncTime+1))
	second, err := store.lastPlayed(context.Background(), "track")
	if err != nil || second.Unix() != syncTime+1 {
		t.Fatalf("stale WAL read: %v %v", second, err)
	}
	if _, err := db.Exec(`UPDATE annotation SET play_count=99`); err == nil {
		t.Fatal("read-only connection allowed a write")
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if unexpected, err := openReadOnlyDB(missing); err == nil {
		unexpected.Close()
		t.Fatal("read-only open created a missing database")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("missing database path was created")
	}
}

func TestInvalidSyncConfiguration(t *testing.T) {
	for _, scenario := range []string{"unknown-library", "bad-date", "no-password", "conflicting-modes", "init-dry-run", "bad-url"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			switch scenario {
			case "unknown-library":
				f.cfg.roots["99"] = "/other"
			case "bad-date":
				f.track("track", "track.mp3", "mp3", 0, "bad-date")
			case "no-password":
				f.cfg.password = ""
			case "conflicting-modes":
				f.cfg.initSyncPlayer = true
			case "init-dry-run":
				f.cfg.syncLastPlayed = false
				f.cfg.initSyncPlayer, f.cfg.dryRun = true, true
			case "bad-url":
				f.cfg.navidromeURL = "https://user:secret@example.com"
			}
			if err := run(context.Background(), f.cfg); err == nil {
				t.Fatal("invalid configuration was accepted")
			}
			if f.pings.Load()+f.plays.Load() != 0 {
				t.Fatal("invalid configuration caused an HTTP request")
			}
		})
	}
}
