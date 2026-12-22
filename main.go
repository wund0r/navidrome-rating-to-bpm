package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	mp4tag "github.com/Sorrow446/go-mp4tag"
	id3v2 "github.com/bogem/id3v2/v2"
	flacvorbis "github.com/go-flac/flacvorbis"
	flac "github.com/go-flac/go-flac"
	_ "modernc.org/sqlite"
)

type TrackRating struct {
	MediaFileID string
	LibraryID   string
	LibraryPath string
	TrackPath   string
	Suffix      string
	Rating      int
	Missing     bool
	LastPlayed  time.Time
}

var libPath string

func main() {
	var cfg options
	flag.StringVar(&cfg.dbPath, "db", "/navidrome.db", "Path to the live Navidrome SQLite DB (opened read-only)")
	flag.StringVar(&cfg.userID, "user-id", "1", "Navidrome user ID whose ratings and playback history to use")
	flag.BoolVar(&cfg.dryRun, "dry-run", false, "Print proposed changes without tag writes or HTTP requests")
	flag.BoolVar(&cfg.clearUnrated, "clear-unrated", false, "Remove BPM tags from unrated tracks (rating 0)")
	flag.BoolVar(&cfg.verbose, "v", false, "Verbose logging")
	flag.BoolVar(&cfg.importLyrionRatings, "import-lyrion-ratings", false, "Fill the selected user's unrated Navidrome tracks from Lyrion")
	flag.BoolVar(&cfg.syncLastPlayed, "sync-last-played", false, "Import newer Lyrion last-played timestamps")
	flag.BoolVar(&cfg.initSyncPlayer, "init-sync-player", false, "Register the sync player, print its ID, and exit")
	flag.StringVar(&cfg.lyrionDB, "lyrion-db", "", "Path to Lyrion persist.db (opened read-only)")
	flag.Var(&cfg.roots, "lyrion-root", "Navidrome library ID=Lyrion absolute music root (repeatable)")
	flag.StringVar(&cfg.navidromeURL, "navidrome-url", "", "Navidrome server URL, including any base path")
	flag.StringVar(&cfg.playerID, "navidrome-player-id", "", "Dedicated sync player with external scrobbling disabled")
	flag.StringVar(&libPath, "lib-path", "", "Custom path to music library root (if not the same as in Navidrome)")
	flag.Parse()
	cfg.password = os.Getenv("NAVIDROME_PASSWORD")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil {
		log.Fatal(err)
	}
}

// exportRating is independent of playback sync, including all its skip/error paths.
func exportRating(tr TrackRating, dryRun, clearUnrated, verbose bool) (bool, error) {
	if tr.Missing || (tr.Suffix != "mp3" && tr.Suffix != "flac" && tr.Suffix != "m4a") {
		return false, nil
	}
	fullPath := resolveTrackPath(tr.LibraryPath, tr.TrackPath)
	if fullPath == "" {
		return false, fmt.Errorf("cannot resolve path for media_file.id=%s", tr.MediaFileID)
	}
	if tr.Rating < 0 || tr.Rating > 5 {
		return false, fmt.Errorf("invalid rating %d for %s", tr.Rating, fullPath)
	}
	if tr.Rating == 0 && !clearUnrated {
		return false, nil
	}
	if _, err := os.Stat(fullPath); err != nil {
		return false, fmt.Errorf("file not found: %s: %w", fullPath, err)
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
		return true, nil
	}
	var err error
	switch tr.Suffix {
	case "mp3":
		err = writeMP3BPM(fullPath, bpmValue, verbose)
	case "flac":
		err = writeFLACBPM(fullPath, bpmValue, verbose)
	case "m4a":
		err = writeM4ABPM(fullPath, bpmValue, verbose)
	}
	if err != nil {
		return false, err
	}
	if bpmValue == nil {
		log.Printf("cleared BPM: %s", fullPath)
	} else if verbose {
		log.Printf("set BPM=%d (rating=%d): %s", *bpmValue, tr.Rating, fullPath)
	}
	return true, nil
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

	if bpm == nil {
		if current.Text == "" {
			if verbose {
				log.Printf("BPM already absent: %s", filename)
			}
			return nil
		}

		tag.DeleteFrames("TBPM")

		if err := tag.Save(); err != nil {
			return fmt.Errorf("save mp3 tag: %w", err)
		}

		return nil
	}

	bpmString := strconv.Itoa(*bpm)

	if current.Text == bpmString {
		if verbose {
			log.Printf("BPM=%s already set: %s", bpmString, filename)
		}
		return nil
	}

	tag.DeleteFrames("TBPM")
	tag.AddTextFrame("TBPM", id3v2.EncodingUTF8, bpmString)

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
	if err != nil && verbose {
		log.Printf("read flac BPM comment: %v", err)
	}

	if bpm == nil {
		if len(current) == 0 {
			if verbose {
				log.Printf("BPM already absent: %s", filename)
			}
			return nil
		}

		cmt.Comments = removeVorbisField(cmt.Comments, "BPM")

		if err := saveFLACVorbisComment(filename, f, cmt, idx); err != nil {
			return err
		}

		return nil
	}

	bpmString := strconv.Itoa(*bpm)

	if len(current) > 0 && current[0] == bpmString {
		if verbose {
			log.Printf("BPM=%s already set: %s", bpmString, filename)
		}
		return nil
	}

	cmt.Comments = removeVorbisField(cmt.Comments, "BPM")

	if err := cmt.Add("BPM", bpmString); err != nil {
		return fmt.Errorf("add flac BPM comment: %w", err)
	}

	if err := saveFLACVorbisComment(filename, f, cmt, idx); err != nil {
		return err
	}

	return nil
}

func saveFLACVorbisComment(filename string, f *flac.File, cmt *flacvorbis.MetaDataBlockVorbisComment, idx int) error {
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

func writeM4ABPM(filename string, bpm *int, verbose bool) error {
	mp4, err := mp4tag.Open(filename)
	if err != nil {
		return fmt.Errorf("open m4a tag: %w", err)
	}
	defer mp4.Close()

	tags, err := mp4.Read()
	if err != nil {
		return fmt.Errorf("read m4a tag: %w", err)
	}

	if bpm == nil {
		if tags.BPM == 0 {
			if verbose {
				log.Printf("BPM already absent: %s", filename)
			}
			return nil
		}

		if err := mp4.Write(&mp4tag.MP4Tags{}, []string{"bpm"}); err != nil {
			return fmt.Errorf("clear m4a BPM tag: %w", err)
		}

		return nil
	}

	bpmValue := int16(*bpm)

	if tags.BPM == bpmValue {
		if verbose {
			log.Printf("BPM=%d already set: %s", *bpm, filename)
		}
		return nil
	}

	if err := mp4.Write(&mp4tag.MP4Tags{BPM: bpmValue}, []string{}); err != nil {
		return fmt.Errorf("write m4a BPM tag: %w", err)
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
