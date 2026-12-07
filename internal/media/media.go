// Package media classifies files and reads what the files say about
// themselves: embedded tags and audio fingerprints.
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.senan.xyz/taglib"
)

// Kind is the kind of a file.
type Kind int

// Kinds of files.
const (
	Other Kind = iota
	Video
	Audio
	Sidecar
	// DVD is a VIDEO_TS folder: the files of a DVD, which Jellyfin
	// plays as one video. Classify does not return it.
	DVD
)

func set(exts ...string) map[string]bool {
	m := make(map[string]bool, len(exts))
	for _, e := range exts {
		m[e] = true
	}
	return m
}

var (
	videoExts = set(".mkv", ".mk3d", ".mp4", ".m4v", ".avi", ".divx", ".xvid", ".mov", ".wmv", ".asf",
		".ts", ".m2ts", ".mts", ".m2t", ".webm", ".mpg", ".mpeg", ".mpe", ".ogm", ".ogv", ".flv", ".f4v",
		".rm", ".rmvb", ".3gp", ".3g2", ".mxf", ".dv", ".wtv", ".dvr-ms", ".iso")
	audioExts    = set(".mp3", ".flac", ".m4a", ".aac", ".ogg", ".oga", ".opus", ".wav", ".wma", ".ape", ".wv", ".aiff", ".aif", ".dsf", ".mka")
	subtitleExts = set(".srt", ".ass", ".ssa", ".vtt", ".sub", ".idx", ".sup")
	lyricExts    = set(".lrc", ".elrc")
)

// Classify returns the kind of the file with name.
func Classify(name string) Kind {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case videoExts[ext]:
		return Video
	case audioExts[ext]:
		return Audio
	case subtitleExts[ext], lyricExts[ext]:
		return Sidecar
	}
	return Other
}

// IsDiscImage reports whether name is a disc image, which Jellyfin
// plays as one video: a DVD or a Blu-ray.
func IsDiscImage(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".iso")
}

// IsSubtitle reports whether name is a subtitle file that Jellyfin
// reads (a sidecar that is not lyrics).
func IsSubtitle(name string) bool {
	return subtitleExts[strings.ToLower(filepath.Ext(name))]
}

// coverNames are the names, without the extension and in lower case, of
// the images that Jellyfin reads as the cover of the album in their
// folder, and artNames are those of the other images of the album that
// it reads there: logos, clear art, disc art, banners, thumbs, and
// backdrops. imageExts are the image extensions that it reads (see its LocalImageProvider).
var (
	coverNames = set("folder", "poster", "cover", "jacket", "default", "albumart")
	artNames   = set("logo", "clearlogo", "clearart", "cdart", "disc", "banner", "landscape", "thumb",
		"fanart", "background", "art", "backdrop")
	imageExts = set(".png", ".jpg", ".jpeg", ".webp", ".tbn", ".gif", ".svg")
)

// numberedBackdrop matches the names of the further backdrops of an
// album, such as fanart-1 and backdrop2. Jellyfin reads the numbers
// from 1 to 20, in order, and stops at the third missing number in a row.
var numberedBackdrop = regexp.MustCompile(`^(?:fanart-|background-|art-|backdrop)(?:[1-9]|1[0-9]|20)$`)

// IsCover reports whether name is an image that Jellyfin reads as the
// cover of the album in its folder, for example cover.jpg or Folder.PNG.
func IsCover(name string) bool {
	base, ok := imageBase(name)
	return ok && coverNames[base]
}

// IsAlbumImage reports whether name is an image that Jellyfin reads as
// an image of the album in its folder: the cover (see IsCover), or
// other album art such as fanart.jpg, fanart-1.jpg, or cdart.png.
// Jellyfin does not read other names, such as front.jpg or back.jpg.
func IsAlbumImage(name string) bool {
	base, ok := imageBase(name)
	return ok && (coverNames[base] || artNames[base] || numberedBackdrop.MatchString(base))
}

// imageBase returns name without its extension and in lower case, if
// the extension is an image extension.
func imageBase(name string) (string, bool) {
	ext := filepath.Ext(name)
	if !imageExts[strings.ToLower(ext)] {
		return "", false
	}
	return strings.ToLower(strings.TrimSuffix(name, ext)), true
}

// SidecarSuffix reports whether name is a sidecar of the main file
// mainName in the same directory, and returns its suffix: the part
// after the base name of the main file, for example ".en.forced.srt".
// The match of the base name ignores case.
func SidecarSuffix(mainName, name string) (string, bool) {
	if Classify(name) != Sidecar {
		return "", false
	}
	return MatchSuffix(mainName, name)
}

// MatchSuffix reports whether name starts with the base name of
// mainName and a dot, whatever the kind of the file, and returns the
// part after the base name. The match of the base name ignores case.
func MatchSuffix(mainName, name string) (string, bool) {
	base := strings.TrimSuffix(mainName, filepath.Ext(mainName))
	if len(name) <= len(base) || !strings.EqualFold(name[:len(base)], base) || name[len(base)] != '.' {
		return "", false
	}
	return name[len(base):], true
}

// sniffSize is how much of a file the content checks read.
const sniffSize = 8 << 10

func head(path string, n int) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // jellybot reads the files that it scans
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, int64(n)))
	if err != nil {
		return nil, fmt.Errorf("media: %w", err)
	}
	return b, nil
}

// textSubtitleFormats are the subtitle formats that releases ship as
// .txt files, each with the shape of its timing lines.
var textSubtitleFormats = []struct {
	name string
	line *regexp.Regexp
}{
	{"SubRip", regexp.MustCompile(`(?m)^\d{1,2}:\d{2}:\d{2}[,.]\d{1,3} *--> *\d{1,2}:\d{2}:\d{2}`)},
	{"MicroDVD", regexp.MustCompile(`(?m)^\{\d+\}\{\d*\}`)},
	{"MPL2", regexp.MustCompile(`(?m)^\[\d+\]\[\d*\]`)},
	{"SubViewer", regexp.MustCompile(`(?m)^\d{2}:\d{2}:\d{2}\.\d{2},\d{2}:\d{2}:\d{2}\.\d{2}\s*$`)},
	{"TMPlayer", regexp.MustCompile(`(?m)^\d{1,2}:\d{2}:\d{2}[:=]`)},
}

// TextSubtitleFormat returns the name of the subtitle format of the
// text file at path (for example "MicroDVD"), or "" if the start of the
// file does not look like subtitles. Two timing lines are necessary, so
// that a note with one time in it is not subtitles.
func TextSubtitleFormat(path string) (string, error) {
	b, err := head(path, sniffSize)
	if err != nil {
		return "", err
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	for _, f := range textSubtitleFormats {
		if len(f.line.FindAllIndex(b, 2)) == 2 {
			return f.name, nil
		}
	}
	return "", nil
}

// IsUTF8 reports whether the file at path is UTF-8 text.
func IsUTF8(path string) (bool, error) {
	b, err := os.ReadFile(path) //nolint:gosec // jellybot reads the files that it scans
	if err != nil {
		return false, fmt.Errorf("media: %w", err)
	}
	return utf8.Valid(b), nil
}

// IsVobSub reports whether the file at path is VobSub data: an MPEG
// program stream, which starts with a pack header. A MicroDVD .sub file
// is text instead.
func IsVobSub(path string) (bool, error) {
	b, err := head(path, 4)
	if err != nil {
		return false, err
	}
	return bytes.Equal(b, []byte{0x00, 0x00, 0x01, 0xba}), nil
}

// Tags are the embedded tags of an audio file that jellybot uses.
type Tags struct {
	Artist      string
	AlbumArtist string
	Album       string
	Title       string
	Track       int
	Disc        int
	DiscTotal   int
	Year        int
	MBRecording string
	MBRelease   string
}

// Complete reports whether the tags name an artist, an album, and a title.
func (t Tags) Complete() bool {
	return (t.AlbumArtist != "" || t.Artist != "") && t.Album != "" && t.Title != ""
}

// ReadTags reads the embedded tags of the audio file at path.
func ReadTags(path string) (Tags, error) {
	raw, err := taglib.ReadTags(path)
	if err != nil {
		return Tags{}, fmt.Errorf("media: read tags: %w", err)
	}

	first := func(keys ...string) string {
		for _, k := range keys {
			for _, v := range raw[k] {
				if v = strings.TrimSpace(v); v != "" {
					return v
				}
			}
		}
		return ""
	}

	t := Tags{
		Artist:      first(taglib.Artist),
		AlbumArtist: first(taglib.AlbumArtist),
		Album:       first(taglib.Album),
		Title:       first(taglib.Title),
		Year:        year(first(taglib.Date, taglib.OriginalDate, taglib.ReleaseDate)),
		MBRecording: first(taglib.MusicBrainzTrackID),
		MBRelease:   first(taglib.MusicBrainzAlbumID),
	}
	t.Track, _ = numberOf(first(taglib.TrackNumber))
	var total int
	t.Disc, total = numberOf(first(taglib.DiscNumber))
	if n, _ := numberOf(first("DISCTOTAL", "TOTALDISCS")); n > 0 {
		total = n
	}
	t.DiscTotal = total
	return t, nil
}

// Duration returns the length of the audio file at path. It is zero if
// TagLib cannot tell the length.
func Duration(path string) (time.Duration, error) {
	p, err := taglib.ReadProperties(path)
	if err != nil {
		return 0, fmt.Errorf("media: read properties: %w", err)
	}
	return p.Length, nil
}

// numberOf parses "3" or "3/12".
func numberOf(s string) (n, total int) {
	a, b, _ := strings.Cut(s, "/")
	n, _ = strconv.Atoi(strings.TrimSpace(a))
	total, _ = strconv.Atoi(strings.TrimSpace(b))
	return max(n, 0), max(total, 0)
}

func year(date string) int {
	if len(date) < 4 {
		return 0
	}
	y, err := strconv.Atoi(date[:4])
	if err != nil {
		return 0
	}
	return y
}

// ErrNoFingerprint is returned when fpcalc does not give a fingerprint.
var ErrNoFingerprint = errors.New("media: fpcalc gave no fingerprint")

// Fingerprint runs fpcalc (the Chromaprint tool) on the audio file at
// path. It returns the fingerprint and the duration in whole seconds.
func Fingerprint(ctx context.Context, fpcalc, path string) (string, int, error) {
	var stdout, stderr bytes.Buffer
	// fpcalc comes from exec.LookPath or from the tests.
	cmd := exec.CommandContext(ctx, fpcalc, "-json", path) //nolint:gosec // see above
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", 0, fmt.Errorf("media: fpcalc: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	var out struct {
		Duration    float64 `json:"duration"`
		Fingerprint string  `json:"fingerprint"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return "", 0, fmt.Errorf("media: fpcalc: %w", err)
	}
	if out.Fingerprint == "" {
		return "", 0, ErrNoFingerprint
	}
	return out.Fingerprint, int(math.Round(out.Duration)), nil
}
