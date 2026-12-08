package jellyfin

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/amwolff/jellybot/internal/ident"
)

func TestSanitize(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"The Matrix", "The Matrix"},
		{"Mission: Impossible", "Mission - Impossible"},
		{"Star Wars:Episode IV", "Star Wars-Episode IV"},
		{"AC/DC", "AC+DC"},
		{`back\slash`, "back+slash"},
		{"What If...?", "What If...!"},
		{"M*A*S*H", "M-A-S-H"},
		{`<"Quoted"> | piped`, "Quoted piped"},
		{"tab\there\nnewline", "tab here newline"},
		{"  lots   of   space  ", "lots of space"},
		{"Trailing dots...", "Trailing dots"},
		{".hidden", "hidden"},
		{"Amélie", "Amélie"},
		{"", ""},
		{"???", "!!!"},
		{"...", ""},
	}
	for _, tt := range tests {
		if got := Sanitize(tt.in); got != tt.want {
			t.Errorf("Sanitize(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestPath(t *testing.T) {
	l := DefaultLayout
	tests := []struct {
		name string
		id   ident.Identity
		ext  string
		want string
	}{
		{
			name: "movie",
			id:   ident.Identity{Kind: ident.KindMovie, Title: "The Matrix", Year: 1999, TMDBID: 603},
			ext:  ".mkv",
			want: "Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603].mkv",
		},
		{
			name: "part of a movie",
			id:   ident.Identity{Kind: ident.KindMovie, Title: "The Matrix", Year: 1999, TMDBID: 603, Part: 2},
			ext:  ".avi",
			want: "Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603]-part2.avi",
		},
		{
			name: "movie, upper-case extension, colon",
			id:   ident.Identity{Kind: ident.KindMovie, Title: "Mission: Impossible", Year: 1996, TMDBID: 954},
			ext:  ".MP4",
			want: "Movies/Mission - Impossible (1996) [tmdbid-954]/Mission - Impossible (1996) [tmdbid-954].mp4",
		},
		{
			name: "movie without year, IMDb only",
			id:   ident.Identity{Kind: ident.KindMovie, Title: "Cube", IMDbID: "tt0123755"},
			ext:  ".mkv",
			want: "Movies/Cube [imdbid-tt0123755]/Cube [imdbid-tt0123755].mkv",
		},
		{
			name: "episode",
			id: ident.Identity{
				Kind: ident.KindEpisode, Title: "Breaking Bad", Year: 2008, TMDBID: 1396,
				Season: 1, Episode: 1, EpisodeTitle: "Pilot",
			},
			ext:  ".mkv",
			want: "Shows/Breaking Bad (2008) [tmdbid-1396]/Season 01/Breaking Bad (2008) - S01E01 - Pilot.mkv",
		},
		{
			name: "special without title",
			id: ident.Identity{
				Kind: ident.KindEpisode, Title: "Doctor Who", Year: 2005, TMDBID: 57243,
				Season: 0, Episode: 3,
			},
			ext:  ".mkv",
			want: "Shows/Doctor Who (2005) [tmdbid-57243]/Season 00/Doctor Who (2005) - S00E03.mkv",
		},
		{
			name: "episode title with slash",
			id: ident.Identity{
				Kind: ident.KindEpisode, Title: "Show", Year: 2020, TMDBID: 1,
				Season: 2, Episode: 105, EpisodeTitle: "Part 1/2",
			},
			ext:  ".mkv",
			want: "Shows/Show (2020) [tmdbid-1]/Season 02/Show (2020) - S02E105 - Part 1+2.mkv",
		},
		{
			name: "track",
			id: ident.Identity{
				Kind: ident.KindTrack, Artist: "Daft Punk", Album: "Discovery", Year: 2001,
				TrackTitle: "One More Time", Track: 1, Disc: 1, DiscTotal: 1,
			},
			ext:  ".flac",
			want: "Music/Daft Punk/Discovery (2001)/01 - One More Time.flac",
		},
		{
			name: "track on second disc",
			id: ident.Identity{
				Kind: ident.KindTrack, Artist: "Pink Floyd", Album: "The Wall",
				TrackTitle: "Hey You", Track: 1, Disc: 2, DiscTotal: 2,
			},
			ext:  ".mp3",
			want: "Music/Pink Floyd/The Wall/2-01 - Hey You.mp3",
		},
		{
			name: "track on first disc of two",
			id: ident.Identity{
				Kind: ident.KindTrack, Artist: "Pink Floyd", Album: "The Wall",
				TrackTitle: "In the Flesh?", Track: 1, Disc: 1, DiscTotal: 2,
			},
			ext:  ".mp3",
			want: "Music/Pink Floyd/The Wall/1-01 - In the Flesh!.mp3",
		},
		{
			name: "track without number",
			id:   ident.Identity{Kind: ident.KindTrack, Artist: "A", Album: "B", TrackTitle: "C"},
			ext:  ".ogg",
			want: "Music/A/B/C.ogg",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := l.Path(tt.id, tt.ext)
			if err != nil {
				t.Fatalf("Path: %v", err)
			}
			if want := filepath.FromSlash(tt.want); got != want {
				t.Fatalf("Path =\n  %s\nwant\n  %s", got, want)
			}
		})
	}
}

// stackRule is the first of the VideoFileStackingRules of Jellyfin
// (Emby.Naming/Common/NamingOptions.cs), without its lookbehind for a
// bracket, which Go does not have. Jellyfin stacks the files whose
// names give the same filename and part type.
var stackRule = regexp.MustCompile(`(?i)^(?P<filename>.*?)[ _.-]+[\(\[]?(?P<parttype>cd|dvd|part|pt|dis[ck])[ _.-]*(?P<number>[0-9]+)[\)\]]?(?:\.[^.]+)?$`)

func TestPathStacks(t *testing.T) {
	for _, title := range []string{"The Matrix", "Harry Potter and the Deathly Hallows: Part 1", "Disc 2"} {
		id := ident.Identity{Kind: ident.KindMovie, Title: title, Year: 2010, TMDBID: 12444}
		whole, err := DefaultLayout.Path(id, ".mkv")
		if err != nil {
			t.Fatal(err)
		}
		if stackRule.MatchString(filepath.Base(whole)) {
			t.Errorf("%s: Jellyfin would take a part in the name of the whole movie", whole)
		}
		base := strings.TrimSuffix(filepath.Base(whole), ".mkv")
		for part := 1; part <= 12; part++ {
			id.Part = part
			p, err := DefaultLayout.Path(id, ".mkv")
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Dir(p) != filepath.Dir(whole) {
				t.Errorf("part %d is in %s, the movie in %s", part, filepath.Dir(p), filepath.Dir(whole))
			}
			m := stackRule.FindStringSubmatch(filepath.Base(p))
			if m == nil || m[1] != base || !strings.EqualFold(m[2], "part") || m[3] != fmt.Sprint(part) {
				t.Errorf("%s: Jellyfin reads %q", p, m)
			}
		}
	}
}

func TestPathErrors(t *testing.T) {
	tests := []ident.Identity{
		{Kind: ident.KindMovie, Title: ""},
		{Kind: ident.KindMovie, Title: "..."},
		{Kind: ident.KindEpisode, Title: "Show", Season: 1, Episode: 0},
		{Kind: ident.KindTrack, Artist: "A", TrackTitle: "C"},
		{Kind: "nope", Title: "x"},
	}
	for _, id := range tests {
		if _, err := DefaultLayout.Path(id, ".mkv"); err == nil {
			t.Errorf("Path(%+v) succeeded, want an error", id)
		}
	}
}

func TestPathTooLong(t *testing.T) {
	long := strings.Repeat("é", 150) // 300 bytes
	// "Show - S01E02 - " and 235 bytes make a file name of exactly 255
	// bytes with ".mkv".
	full := ident.Identity{Kind: ident.KindEpisode, Title: "Show", TMDBID: 1, Season: 1, Episode: 2, EpisodeTitle: strings.Repeat("x", 235)}

	got, err := DefaultLayout.Path(full, ".mkv", ".srt")
	if err != nil {
		t.Fatalf("Path of a 255-byte name: %v", err)
	}
	if n := len(filepath.Base(got)); n != MaxName {
		t.Fatalf("file name has %d bytes, want %d", n, MaxName)
	}
	if got, err := DefaultLayout.Path(full, ".webm"); err == nil {
		t.Fatalf("Path of a 256-byte name = %q, want an error", got)
	}

	tests := []struct {
		name     string
		id       ident.Identity
		sidecars []string
	}{
		{"movie title", ident.Identity{Kind: ident.KindMovie, Title: long, Year: 2000, TMDBID: 1}, nil},
		{"series title", ident.Identity{Kind: ident.KindEpisode, Title: long, TMDBID: 1, Season: 1, Episode: 2}, nil},
		{"episode title", ident.Identity{Kind: ident.KindEpisode, Title: "Show", TMDBID: 1, Season: 1, Episode: 2, EpisodeTitle: long}, nil},
		{"artist", ident.Identity{Kind: ident.KindTrack, Artist: long, Album: "B", TrackTitle: "C"}, nil},
		{"track title", ident.Identity{Kind: ident.KindTrack, Artist: "A", Album: "B", TrackTitle: long, Track: 1}, nil},
		{"sidecar", full, []string{".srt", ".en.srt"}},
	}
	for _, tt := range tests {
		if got, err := DefaultLayout.Path(tt.id, ".mkv", tt.sidecars...); err == nil {
			t.Errorf("%s: Path = %q, want an error", tt.name, got)
		}
	}
}

func TestUnidentifiedAndSidecar(t *testing.T) {
	rel := filepath.Join("sub", "the other movie with Mace Windu.mkv")
	got := DefaultLayout.UnidentifiedPath(rel)
	if want := filepath.Join("Unidentified", "sub", "the other movie with Mace Windu.mkv"); got != want {
		t.Fatalf("UnidentifiedPath = %q, want %q", got, want)
	}
	flat := DefaultLayout
	flat.FlatUnidentified = true
	if got, want := flat.UnidentifiedPath(rel), filepath.Join("Unidentified", "the other movie with Mace Windu.mkv"); got != want {
		t.Fatalf("flat UnidentifiedPath = %q, want %q", got, want)
	}

	main := filepath.FromSlash("Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603].mkv")
	if got, want := SidecarPath(main, ".en.forced.srt"), filepath.FromSlash("Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603].en.forced.srt"); got != want {
		t.Fatalf("SidecarPath = %q, want %q", got, want)
	}
}

func TestLayoutValidate(t *testing.T) {
	if err := DefaultLayout.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "/abs", "../up", "a/../../b"} {
		l := DefaultLayout
		l.Music = bad
		if err := l.Validate(); err == nil {
			t.Errorf("Validate accepted %q", bad)
		}
	}
	l := DefaultLayout
	l.Movies = "Media/Films"
	if err := l.Validate(); err != nil {
		t.Errorf("Validate rejected a nested directory: %v", err)
	}
}

func TestDVDPath(t *testing.T) {
	matrix := ident.Identity{Kind: ident.KindMovie, Title: "The Matrix", Year: 1999, TMDBID: 603}
	got, err := DefaultLayout.DVDPath(matrix, "video_ts")
	if want := filepath.FromSlash("Movies/The Matrix (1999) [tmdbid-603]/video_ts"); err != nil || got != want {
		t.Fatalf("DVDPath = %q, %v; want %q", got, err, want)
	}
	pilot := ident.Identity{Kind: ident.KindEpisode, Title: "Breaking Bad", Year: 2008, TMDBID: 1396, Season: 1, Episode: 1}
	long := ident.Identity{Kind: ident.KindMovie, Title: strings.Repeat("x", 300), TMDBID: 1}
	for _, id := range []ident.Identity{pilot, long, {Kind: ident.KindMovie}} {
		if got, err := DefaultLayout.DVDPath(id, "VIDEO_TS"); err == nil {
			t.Errorf("DVDPath(%+v) = %q, want an error", id, got)
		}
	}

	rel := filepath.FromSlash("sub/tmdb:603/VIDEO_TS")
	if got, want := DefaultLayout.UnidentifiedDVDPath(rel), filepath.FromSlash("Unidentified/sub/tmdb:603/VIDEO_TS"); got != want {
		t.Fatalf("UnidentifiedDVDPath = %q, want %q", got, want)
	}
	flat := DefaultLayout
	flat.FlatUnidentified = true
	if got, want := flat.UnidentifiedDVDPath(rel), filepath.FromSlash("Unidentified/tmdb:603/VIDEO_TS"); got != want {
		t.Fatalf("flat UnidentifiedDVDPath = %q, want %q", got, want)
	}
}
