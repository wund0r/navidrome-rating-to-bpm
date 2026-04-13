package main

import (
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	id3v2 "github.com/bogem/id3v2/v2"
	flacvorbis "github.com/go-flac/flacvorbis"
	flac "github.com/go-flac/go-flac"
	_ "modernc.org/sqlite"
)

type TrackRating struct {
	MediaFileID string
	LibraryPath string
	TrackPath   string
	Suffix      string
	Rating      int
	Missing     bool
}

var libPath string

func main() {
	var (
		dbPath       = flag.String("db", "/navidrome.db", "Path to Navidrome SQLite DB")
		userID       = flag.String("user-id", "1", "Navidrome user ID whose ratings should be exported REQUIRED")
		dryRun       = flag.Bool("dry-run", false, "Print actions without changing files")
		clearUnrated = flag.Bool("clear-unrated", false, "Remove BPM tags from unrated tracks (rating 0)")
		verbose      = flag.Bool("v", false, "Verbose logging")
	)
	flag.StringVar(&libPath, "lib-path", "", "Custom path to music library root (if not the same as in Navidrome)")
	flag.Parse()

	if *dbPath == "" {
		flag.Usage()
		os.Exit(2)
	}

	if err := run(*dbPath, *userID, *dryRun, *clearUnrated, *verbose); err != nil {
		log.Fatal(err)
	}
}

func run(dbPath, userID string, dryRun, clearUnrated, verbose bool) error {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return fmt.Errorf("open sqlite db: %w", err)
	}
	defer db.Close()

	const q = `
SELECT
    mf.id,
    l.path AS library_path,
    mf.path AS track_path,
    lower(COALESCE(mf.suffix, '')) AS suffix,
    COALESCE(a.rating, 0) AS rating,
    COALESCE(mf.missing, 0) AS missing
FROM media_file mf
JOIN library l
  ON l.id = mf.library_id
LEFT JOIN annotation a
  ON a.item_id = mf.id
 AND a.user_id = ?
WHERE lower(COALESCE(mf.suffix, '')) IN ('mp3', 'flac')
ORDER BY mf.path;
`

	rows, err := db.Query(q, userID)
	if err != nil {
		return fmt.Errorf("query ratings: %w", err)
	}
	defer rows.Close()

	var (
		totalSeen    int
		totalChanged int
		totalSkipped int
		totalErrors  int
	)

	for rows.Next() {
		var tr TrackRating
		if err := rows.Scan(&tr.MediaFileID, &tr.LibraryPath, &tr.TrackPath, &tr.Suffix, &tr.Rating, &tr.Missing); err != nil {
			totalErrors++
			log.Printf("scan row: %v", err)
			continue
		}
		totalSeen++

		if tr.Missing {
			totalSkipped++
			if verbose {
				log.Printf("skip missing: media_file.id=%s", tr.MediaFileID)
			}
			continue
		}

		fullPath := resolveTrackPath(tr.LibraryPath, tr.TrackPath)
		if fullPath == "" {
			totalErrors++
			log.Printf("cannot resolve path for media_file.id=%s", tr.MediaFileID)
			continue
		}

		if _, err := os.Stat(fullPath); err != nil {
			totalErrors++
			log.Printf("file not found: %s (%v)", fullPath, err)
			continue
		}

		if tr.Rating < 0 || tr.Rating > 5 {
			totalErrors++
			log.Printf("invalid rating %d for %s", tr.Rating, fullPath)
			continue
		}

		if tr.Rating == 0 && !clearUnrated {
			totalSkipped++
			if verbose {
				log.Printf("skip unrated: %s", fullPath)
			}
			continue
		}

		var bpmValue *int
		if tr.Rating > 0 {
			v := ratingToBPM(tr.Rating)
			bpmValue = &v
		}

		if dryRun {
			if bpmValue == nil {
				log.Printf("[dry-run] clear BPM: %s", fullPath)
			} else {
				log.Printf("[dry-run] set BPM=%d (rating=%d): %s", *bpmValue, tr.Rating, fullPath)
			}
			totalChanged++
			continue
		}

		switch strings.ToLower(tr.Suffix) {
		case "mp3":
			err = writeMP3BPM(fullPath, bpmValue, verbose)
		case "flac":
			err = writeFLACBPM(fullPath, bpmValue, verbose)
		default:
			totalSkipped++
			continue
		}

		if err != nil {
			totalErrors++
			log.Printf("update failed: %s: %v", fullPath, err)
			continue
		}

		totalChanged++
		if bpmValue == nil {
			log.Printf("cleared BPM: %s", fullPath)
		} else if verbose {
			log.Printf("set BPM=%d (rating=%d): %s", *bpmValue, tr.Rating, fullPath)
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("rows iteration: %w", err)
	}

	log.Printf("done: seen=%d changed=%d skipped=%d errors=%d", totalSeen, totalChanged, totalSkipped, totalErrors)
	return nil
}

func resolveTrackPath(libraryPath, trackPath string) string {
	if trackPath == "" {
		return ""
	}

	if filepath.IsAbs(trackPath) {
		return filepath.Clean(trackPath)
	}

	if libraryPath == "" {
		return filepath.Clean(trackPath)
	}
	if libPath != "" {
		libraryPath = libPath
	}

	return filepath.Clean(filepath.Join(libraryPath, trackPath))
}

func ratingToBPM(stars int) int {
	return stars * 20
}

func writeMP3BPM(filename string, bpm *int, verbose bool) error {
	tag, err := id3v2.Open(filename, id3v2.Options{Parse: true})
	if err != nil {
		return fmt.Errorf("open mp3 tag: %w", err)
	}
	defer func() {
		_ = tag.Close()
	}()

	current := tag.GetTextFrame("TBPM")
	bpmString := strconv.Itoa(*bpm)

	if bpmString == current.Text || bpm == nil {
		if verbose {
			log.Printf("rating %s already set to %s", bpmString, filename)
		}
		return nil
	}

	tag.DeleteFrames("TBPM")
	tag.AddTextFrame("TBPM", id3v2.EncodingUTF8, strconv.Itoa(*bpm))

	if err := tag.Save(); err != nil {
		return fmt.Errorf("save mp3 tag: %w", err)
	}
	return nil
}

func writeFLACBPM(filename string, bpm *int, verbose bool) error {
	f, err := flac.ParseFile(filename)
	if err != nil {
		return fmt.Errorf("parse flac: %w", err)
	}

	cmt, idx, err := getOrCreateVorbisComment(f)
	if err != nil {
		return err
	}

	current, err := cmt.Get("BPM")
	if err != nil {
		log.Printf("ERROR %s", err)
	}

	bpmString := strconv.Itoa(*bpm)

	if len(current) > 0 && (bpmString == current[0] || bpm == nil) {
		if verbose {
			log.Printf("rating %s already set to %s", bpmString, filename)
		}
		return nil
	}

	cmt.Comments = removeVorbisField(cmt.Comments, "BPM")
	if err := cmt.Add("BPM", strconv.Itoa(*bpm)); err != nil {
		return fmt.Errorf("add flac BPM comment: %w", err)
	}

	meta := cmt.Marshal()
	if idx >= 0 && idx < len(f.Meta) {
		f.Meta[idx] = &meta
	} else {
		f.Meta = append(f.Meta, &meta)
	}

	if err := f.Save(filename); err != nil {
		return fmt.Errorf("save flac: %w", err)
	}
	return nil
}

func getOrCreateVorbisComment(f *flac.File) (*flacvorbis.MetaDataBlockVorbisComment, int, error) {
	for i, meta := range f.Meta {
		if meta == nil {
			continue
		}
		if meta.Type == flac.VorbisComment {
			cmt, err := flacvorbis.ParseFromMetaDataBlock(*meta)
			if err != nil {
				return nil, -1, fmt.Errorf("parse flac vorbis comment: %w", err)
			}
			return cmt, i, nil
		}
	}

	cmt := flacvorbis.New()

	return cmt, len(f.Meta), nil
}

func removeVorbisField(comments []string, key string) []string {
	out := comments[:0]
	for _, c := range comments {
		k, _, ok := strings.Cut(c, "=")
		if !ok {
			out = append(out, c)
			continue
		}
		if strings.EqualFold(k, key) {
			continue
		}
		out = append(out, c)
	}
	return out
}
