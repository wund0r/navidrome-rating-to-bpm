package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type syncFixture struct {
	t       *testing.T
	db, lms *sql.DB
	cfg     options
	root    string
	plays   atomic.Int32
	pings   atomic.Int32
	ratings atomic.Int32
	// Hooks are configured before the server receives requests.
	onPing   func()
	onSubmit func(http.ResponseWriter, *http.Request) bool
	onRating func(http.ResponseWriter, *http.Request) bool
	identity string
}

func execSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) *syncFixture {
	t.Helper()
	dir := t.TempDir()
	f := &syncFixture{t: t, root: filepath.Join(dir, "music"), identity: "sync-player"}
	f.cfg = options{
		dbPath: filepath.Join(dir, "navidrome.db"), userID: "user-1",
		syncLastPlayed: true, lyrionDB: filepath.Join(dir, "persist.db"),
		roots: libraryRoots{"1": "/lms/music"}, playerID: "sync-player", password: "test-secret",
	}
	if err := os.MkdirAll(f.root, 0755); err != nil {
		t.Fatal(err)
	}
	var err error
	f.db, err = sql.Open("sqlite", f.cfg.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	f.lms, err = sql.Open("sqlite", f.cfg.lyrionDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.db.Close(); f.lms.Close() })
	execSQL(t, f.db, `PRAGMA journal_mode=WAL`)
	execSQL(t, f.db, `CREATE TABLE user (id TEXT PRIMARY KEY, user_name TEXT);
 CREATE TABLE library (id INTEGER PRIMARY KEY, path TEXT);
 CREATE TABLE media_file (id TEXT PRIMARY KEY, library_id INTEGER, path TEXT, suffix TEXT, missing INTEGER DEFAULT 0);
 CREATE TABLE annotation (item_id TEXT, user_id TEXT, item_type TEXT, rating INTEGER DEFAULT 0,
 play_date DATETIME, play_count INTEGER DEFAULT 0, starred INTEGER DEFAULT 0,
 PRIMARY KEY(item_id, user_id, item_type));
 CREATE TABLE player (id TEXT PRIMARY KEY, user_id TEXT, client TEXT, scrobble_enabled INTEGER);
 INSERT INTO user VALUES ('user-1', 'listener');`)
	execSQL(t, f.db, `INSERT INTO library VALUES (1, ?)`, f.root)
	execSQL(t, f.db, `INSERT INTO player VALUES (?, ?, ?, 0)`, f.cfg.playerID, f.cfg.userID, syncClientName)
	execSQL(t, f.lms, `CREATE TABLE tracks_persistent (url TEXT, lastPlayed INTEGER, rating INTEGER)`)
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.cfg.navidromeURL = srv.URL + "/music"
	return f
}

func (f *syncFixture) track(id, name, suffix string, rating int, lastPlayed string) {
	f.t.Helper()
	execSQL(f.t, f.db, `INSERT INTO media_file(id, library_id, path, suffix) VALUES (?, 1, ?, ?)`, id, name, suffix)
	if lastPlayed != "" || rating != 0 {
		execSQL(f.t, f.db, `INSERT INTO annotation(item_id,user_id,item_type,rating,play_date,play_count,starred)
 VALUES (?, ?, 'media_file', ?, NULLIF(?, ''), 7, 1)`, id, f.cfg.userID, rating, lastPlayed)
	}
}

func (f *syncFixture) lyrion(name string, ts int64) {
	f.t.Helper()
	f.lyrionRow(name, ts, nil)
}

func (f *syncFixture) lyrionRow(name string, lastPlayed, rating any) {
	f.t.Helper()
	u := url.URL{Scheme: "file", Path: "/lms/music/" + name}
	execSQL(f.t, f.lms, `INSERT INTO tracks_persistent(url,lastPlayed,rating) VALUES (?, ?, ?)`, u.String(), lastPlayed, rating)
}

func (f *syncFixture) serve(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	wantToken := fmt.Sprintf("%x", md5.Sum([]byte(f.cfg.password+q.Get("s"))))
	if r.Method != http.MethodPost || q.Get("u") != "listener" || q.Get("t") != wantToken || q.Get("c") != syncClientName {
		f.t.Errorf("invalid method, user, authentication, or client")
		w.WriteHeader(401)
		return
	}
	cookieName := fmt.Sprintf("nd-player-%x", "listener")
	if f.cfg.playerID != "" {
		cookie, err := r.Cookie(cookieName)
		if err != nil || cookie.Value != f.cfg.playerID {
			f.t.Errorf("missing expected player cookie")
			w.WriteHeader(401)
			return
		}
	}
	if f.identity != "" {
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: f.identity, Path: "/music"})
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/music/rest/ping":
		f.pings.Add(1)
		if f.onPing != nil {
			f.onPing()
		}
	case "/music/rest/setRating":
		f.ratings.Add(1)
		stars, err := strconv.Atoi(q.Get("rating"))
		if err != nil || stars < 1 || stars > 5 || q.Get("id") == "" {
			f.t.Error("invalid setRating request")
			w.WriteHeader(400)
			return
		}
		if f.onRating != nil && f.onRating(w, r) {
			return
		}
		if err := f.commitRating(q.Get("id"), stars); err != nil {
			f.t.Error(err)
			w.WriteHeader(500)
			return
		}
	case "/music/rest/scrobble":
		f.plays.Add(1)
		if q.Get("submission") != "true" {
			f.t.Error("expected submission=true")
		}
		if f.onSubmit != nil && f.onSubmit(w, r) {
			return
		}
		if err := f.commit(r); err != nil {
			f.t.Error(err)
			w.WriteHeader(500)
			return
		}
	default:
		f.t.Errorf("unexpected path %s", r.URL.Path)
		w.WriteHeader(404)
		return
	}
	fmt.Fprint(w, `{"subsonic-response":{"status":"ok","type":"navidrome","version":"1.16.1"}}`)
}

func (f *syncFixture) commitRating(id string, stars int) error {
	_, err := f.db.Exec(`INSERT INTO annotation(item_id,user_id,item_type,rating) VALUES (?, ?, 'media_file', ?)
 ON CONFLICT(item_id,user_id,item_type) DO UPDATE SET rating=excluded.rating`, id, f.cfg.userID, stars)
	return err
}

func (f *syncFixture) commit(r *http.Request) error {
	q := r.URL.Query()
	ms, err := strconv.ParseInt(q.Get("time"), 10, 64)
	if err != nil || ms < 1_000_000_000_000 {
		return fmt.Errorf("timestamp must be epoch milliseconds")
	}
	var disabled int
	if err := f.db.QueryRow(`SELECT scrobble_enabled FROM player WHERE id = ?`, f.cfg.playerID).Scan(&disabled); err != nil || disabled != 0 {
		return fmt.Errorf("submission reached a player without disabled external scrobbling")
	}
	_, err = f.db.Exec(`INSERT INTO annotation(item_id,user_id,item_type,play_date,play_count)
 VALUES (?, ?, 'media_file', ?, 1)
 ON CONFLICT(item_id,user_id,item_type) DO UPDATE SET
 play_date=max(COALESCE(play_date,''),excluded.play_date), play_count=play_count+1`,
		q.Get("id"), f.cfg.userID, time.UnixMilli(ms).UTC().Format(time.RFC3339Nano))
	return err
}

const syncTime int64 = 1_700_000_000

func dateAt(seconds int64) string { return time.Unix(seconds, 0).UTC().Format(time.RFC3339Nano) }

func TestRunSyncAndRepeat(t *testing.T) {
	f := newFixture(t)
	f.track("rated", "a.mp3", "mp3", 3, dateAt(syncTime-1))
	filename := filepath.Join(f.root, "a.mp3")
	if err := os.WriteFile(filename, []byte("audio payload"), 0644); err != nil {
		t.Fatal(err)
	}
	bpm := 60
	if err := writeMP3BPM(filename, &bpm, false); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filename)
	f.track("equal", "b.mp3", "mp3", 0, dateAt(syncTime))
	f.track("older", "c.mp3", "mp3", 0, dateAt(syncTime+1))
	f.track("unrated", "d.mp3", "mp3", 0, "")
	f.track("opus", "e.opus", "opus", 0, "")
	f.track("missing", "f.mp3", "mp3", 0, "")
	execSQL(t, f.db, `UPDATE media_file SET missing=1 WHERE id='missing'`)
	f.track("unmatched", "g.mp3", "mp3", 0, "")
	for _, name := range []string{"a.mp3", "b.mp3", "c.mp3", "d.mp3", "e.opus", "f.mp3"} {
		f.lyrion(name, syncTime)
	}
	// Another item type and another user's history must not interfere.
	execSQL(t, f.db, `INSERT INTO annotation(item_id,user_id,item_type,rating,play_date) VALUES
 ('unrated', 'user-1', 'album', 5, ?), ('unrated', 'user-2', 'media_file', 5, ?)`, dateAt(syncTime+2), dateAt(syncTime+2))
	for i := 0; i < 2; i++ {
		if err := run(context.Background(), f.cfg); err != nil {
			t.Fatal(err)
		}
		if f.plays.Load() != 3 {
			t.Fatalf("run %d: got %d submissions, want 3 total", i, f.plays.Load())
		}
	}
	var count, rating, starred int
	var date string
	if err := f.db.QueryRow(`SELECT play_count,rating,starred,play_date FROM annotation WHERE item_id='rated' AND item_type='media_file'`).Scan(&count, &rating, &starred, &date); err != nil {
		t.Fatal(err)
	}
	if count != 8 || rating != 3 || starred != 1 {
		t.Fatalf("unexpected annotation: count=%d rating=%d starred=%d", count, rating, starred)
	}
	after, _ := os.ReadFile(filename)
	if !bytes.Equal(before, after) {
		t.Fatal("an already-correct BPM tag was rewritten")
	}
}

func TestUnsafePlayerStopsBeforeSubmission(t *testing.T) {
	for _, scenario := range []string{"enabled", "wrong-user", "wrong-client", "deleted", "different-cookie", "missing-cookie", "enabled-after-ping"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			f.track("track", "track.mp3", "mp3", 0, "")
			f.lyrion("track.mp3", syncTime)
			switch scenario {
			case "enabled":
				execSQL(t, f.db, `UPDATE player SET scrobble_enabled=1`)
			case "wrong-user":
				execSQL(t, f.db, `UPDATE player SET user_id='user-2'`)
			case "wrong-client":
				execSQL(t, f.db, `UPDATE player SET client='some-other-client'`)
			case "deleted":
				execSQL(t, f.db, `DELETE FROM player`)
			case "different-cookie":
				f.identity = "different-player"
			case "missing-cookie":
				f.identity = ""
			case "enabled-after-ping":
				f.onPing = func() { _, _ = f.db.Exec(`UPDATE player SET scrobble_enabled=1`) }
			}
			if err := run(context.Background(), f.cfg); err == nil {
				t.Fatal("unsafe configuration was accepted")
			}
			if f.plays.Load() != 0 {
				t.Fatal("submitted a play despite failed safety checks")
			}
		})
	}
}

func TestPlayerSettingCheckedBeforeEachTrack(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"a", "b"} {
		f.track(id, id+".mp3", "mp3", 0, "")
		f.lyrion(id+".mp3", syncTime)
	}
	f.onSubmit = func(w http.ResponseWriter, r *http.Request) bool {
		if err := f.commit(r); err != nil {
			t.Error(err)
		}
		_, _ = f.db.Exec(`UPDATE player SET scrobble_enabled=1`)
		fmt.Fprint(w, `{"subsonic-response":{"status":"ok"}}`)
		return true
	}
	if err := run(context.Background(), f.cfg); err == nil || f.plays.Load() != 1 {
		t.Fatalf("wanted stop after one submission: plays=%d err=%v", f.plays.Load(), err)
	}
}

func TestDryRunHasNoWritesOrRequests(t *testing.T) {
	f := newFixture(t)
	f.track("track", "track.mp3", "mp3", 5, "")
	f.lyrion("track.mp3", syncTime)
	filename := filepath.Join(f.root, "track.mp3")
	before := []byte("original audio bytes")
	if err := os.WriteFile(filename, before, 0644); err != nil {
		t.Fatal(err)
	}
	f.cfg.dryRun = true
	f.cfg.password = ""
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.pings.Load()+f.plays.Load() != 0 {
		t.Fatal("dry run made an HTTP request")
	}
	after, _ := os.ReadFile(filename)
	if !bytes.Equal(before, after) {
		t.Fatal("dry run modified a music file")
	}
	var date sql.NullString
	if err := f.db.QueryRow(`SELECT play_date FROM annotation WHERE item_id='track'`).Scan(&date); err != nil || date.Valid {
		t.Fatalf("dry run updated last played: %v %v", date, err)
	}
}

func TestInitOnlyPings(t *testing.T) {
	f := newFixture(t)
	f.cfg.syncLastPlayed = false
	f.cfg.initSyncPlayer = true
	f.cfg.playerID = ""
	f.cfg.lyrionDB = ""
	f.cfg.roots = nil
	execSQL(t, f.db, `UPDATE player SET scrobble_enabled=1`)
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.pings.Load() != 1 || f.plays.Load() != 0 {
		t.Fatal("init mode must only register/check the player")
	}
}

func TestSubmissionVerificationDoesNotRetry(t *testing.T) {
	for _, scenario := range []string{"http-error-after-commit", "lost-response-after-commit", "ok-without-commit", "subsonic-failure", "authentication-failure"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			f.track("track", "track.mp3", "mp3", 0, "")
			f.lyrion("track.mp3", syncTime)
			committed := strings.Contains(scenario, "after-commit")
			f.onSubmit = func(w http.ResponseWriter, r *http.Request) bool {
				if committed {
					if err := f.commit(r); err != nil {
						t.Error(err)
					}
				}
				switch scenario {
				case "http-error-after-commit":
					w.WriteHeader(500)
				case "lost-response-after-commit":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
					} else {
						conn.Close()
					}
				case "ok-without-commit":
					fmt.Fprint(w, `{"subsonic-response":{"status":"ok"}}`)
				case "subsonic-failure":
					fmt.Fprint(w, `{"subsonic-response":{"status":"failed","error":{"code":70}}}`)
				case "authentication-failure":
					fmt.Fprint(w, `{"subsonic-response":{"status":"failed","error":{"code":40,"message":"test-secret"}}}`)
				}
				return true
			}
			err := run(context.Background(), f.cfg)
			if (err == nil) != committed {
				t.Fatalf("committed=%t err=%v", committed, err)
			}
			if err != nil && strings.Contains(err.Error(), f.cfg.password) {
				t.Fatal("error leaked credentials")
			}
			if committed {
				if err := run(context.Background(), f.cfg); err != nil {
					t.Fatal(err)
				}
			}
			if f.plays.Load() != 1 {
				t.Fatalf("submission retried: %d", f.plays.Load())
			}
		})
	}
}

func TestConcurrentNavidromePlayIsSkipped(t *testing.T) {
	f := newFixture(t)
	f.track("track", "track.mp3", "mp3", 0, dateAt(syncTime-1))
	f.lyrion("track.mp3", syncTime)
	// The initial candidate snapshot is older than this normal listening event.
	f.onPing = func() { _, _ = f.db.Exec(`UPDATE annotation SET play_date=?`, dateAt(syncTime+1)) }
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.plays.Load() != 0 {
		t.Fatal("submitted after a newer Navidrome play")
	}
}

func TestRatingFailureDoesNotBlockPlayback(t *testing.T) {
	f := newFixture(t)
	f.track("a", "a.flac", "flac", 4, "") // File is absent, so rating export fails.
	f.track("b", "b.mp3", "mp3", 0, "")
	f.lyrion("a.flac", syncTime)
	f.lyrion("b.mp3", syncTime)
	if err := run(context.Background(), f.cfg); err == nil {
		t.Fatal("rating failure must result in a nonzero exit")
	}
	if f.plays.Load() != 2 {
		t.Fatal("rating failure blocked playback sync")
	}
}

func TestAmbiguousMatchesAreSkipped(t *testing.T) {
	for _, source := range []string{"lyrion", "navidrome"} {
		t.Run(source, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.importLyrionRatings = true
			f.track("a", "same.mp3", "mp3", 0, "")
			f.lyrionRow("same.mp3", syncTime, 80)
			if source == "lyrion" {
				f.lyrionRow("same.mp3", nil, nil)
			} else {
				f.track("b", filepath.Join(f.root, "same.mp3"), "mp3", 0, "")
			}
			if err := run(context.Background(), f.cfg); err != nil {
				t.Fatal(err)
			}
			if f.plays.Load()+f.ratings.Load() != 0 {
				t.Fatal("ambiguous track was synced")
			}
		})
	}
}

func TestRatingsOnlyNeedsNoSyncConfiguration(t *testing.T) {
	f := newFixture(t)
	f.cfg.syncLastPlayed = false
	f.cfg.navidromeURL = ""
	f.cfg.password = ""
	f.cfg.lyrionDB = "/does/not/exist"
	f.track("track", "track.mp3", "mp3", 0, "")
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.plays.Load()+f.pings.Load() != 0 {
		t.Fatal("rating-only run contacted Navidrome")
	}
}

func TestStaleDatabaseStopsAfterFirstUnconfirmedSuccess(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"a", "b"} {
		f.track(id, id+".mp3", "mp3", 0, "")
		f.lyrion(id+".mp3", syncTime)
	}
	// A main-file-only mount can see the last checkpoint while the server writes
	// newer annotations to an invisible WAL. Reproduce that stale view using a
	// checkpointed copy; the fake API continues writing to the live database.
	execSQL(t, f.db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	livePath := f.cfg.dbPath
	checkpoint, err := os.ReadFile(livePath)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.dbPath = filepath.Join(t.TempDir(), "navidrome.db")
	if err := os.WriteFile(f.cfg.dbPath, checkpoint, 0600); err != nil {
		t.Fatal(err)
	}
	err = run(context.Background(), f.cfg)
	var safety *syncSafetyError
	if !errors.As(err, &safety) {
		t.Fatalf("unconfirmed API success must stop the run: %v", err)
	}
	for _, detail := range []string{"requested=" + dateAt(syncTime), "observed=never", "-wal", "directory"} {
		if !strings.Contains(err.Error(), detail) {
			t.Errorf("missing diagnostic %q: %v", detail, err)
		}
	}
	if f.plays.Load() != 1 {
		t.Fatalf("continued submitting with a stale database: %d plays", f.plays.Load())
	}

	// Once the live directory is visible, the already-applied first play is
	// skipped and only the remaining track is submitted.
	f.cfg.dbPath = livePath
	if err := run(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.plays.Load() != 2 {
		t.Fatalf("replayed a confirmed update: %d total plays", f.plays.Load())
	}
	for _, id := range []string{"a", "b"} {
		var count int
		if err := f.db.QueryRow(`SELECT play_count FROM annotation WHERE item_id=?`, id).Scan(&count); err != nil || count != 1 {
			t.Errorf("track %s: count=%d err=%v", id, count, err)
		}
	}
}
