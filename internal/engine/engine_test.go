package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/amwolff/jellybot/internal/fsop"
	"github.com/amwolff/jellybot/internal/ident"
	"github.com/amwolff/jellybot/internal/jellyfin"
	"github.com/amwolff/jellybot/internal/media"
	"github.com/amwolff/jellybot/internal/provider/providertest"
	"github.com/amwolff/jellybot/internal/store"
	"github.com/amwolff/jellybot/internal/subconv"
)

func write(t *testing.T, root, rel string, size int) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte(rel), size/max(len(rel), 1)+1)[:size]
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeData(t *testing.T, root, rel, data string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkOthers(t *testing.T, got []string, want ...string) {
	t.Helper()
	for i := range want {
		want[i] = filepath.FromSlash(want[i])
	}
	if !slices.Equal(got, want) {
		t.Fatalf("others = %q, want %q", got, want)
	}
}

func rels(rows []Row) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Rel)
		for _, sc := range r.Sidecars {
			line := "  " + sc.Rel + " " + sc.Suffix
			if sc.Format != "" {
				line += " (" + sc.Format + ")"
			}
			out = append(out, line)
		}
		for _, w := range r.Warnings {
			out = append(out, "  ⚠ "+w.Rel+": "+w.Text)
		}
		for _, c := range r.AlbumImages {
			out = append(out, "  image "+c.Rel)
		}
		for _, part := range r.Parts {
			out = append(out, "  part "+part.Rel)
		}
	}
	return out
}

func TestWalkSubtitleDirs(t *testing.T) {
	src := t.TempDir()
	// One video: a subtitle file in Subs goes with it, whatever its name.
	write(t, src, "Movie.2020.mkv", 10)
	write(t, src, "Movie.2020.en.srt", 10)
	write(t, src, "Subs/2_English.srt", 10)
	write(t, src, "Subs/3_English.srt", 10)
	write(t, src, "Subs/English.srt", 10)
	write(t, src, "Subs/Movie.2020.fr.srt", 10)
	write(t, src, "Subs/song.lrc", 10) // lyrics do not come from Subs
	write(t, src, "Subs/notes.nfo", 10)
	write(t, src, "Subs/.hidden.srt", 10)
	write(t, src, "Subs/deeper/Movie.2020.de.srt", 10) // one level only
	write(t, src, "song.flac", 10)                     // not a video
	// Two videos: only the names tell which subtitles go where.
	write(t, src, "show/ep1.mkv", 10)
	write(t, src, "show/ep2.mkv", 10)
	write(t, src, "show/Subtitles/ep1.en.srt", 10)
	write(t, src, "show/Subtitles/English.srt", 10)
	// A directory with videos is not a subtitle directory.
	write(t, src, "anime/ep1.mkv", 10)
	write(t, src, "anime/Sub/ep1.mkv", 10)
	write(t, src, "anime/Sub/ep1.ass", 10)
	write(t, src, "anime/Sub/English.srt", 10)

	j := filepath.FromSlash
	movie := []string{
		"Movie.2020.mkv",
		"  Movie.2020.en.srt .en.srt",
		"  " + j("Subs/2_English.srt") + " .2.English.srt",
		"  " + j("Subs/3_English.srt") + " .3.English.srt",
		"  " + j("Subs/English.srt") + " .English.srt",
		"  " + j("Subs/Movie.2020.fr.srt") + " .fr.srt",
	}

	got, others, err := Walk(Options{Source: src, Dest: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(movie), "song.flac")
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("Walk =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	// Without recursion, only the files of the source count.
	checkOthers(t, others)

	got, others, err = Walk(Options{Source: src, Dest: t.TempDir(), Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	want = append(slices.Clone(movie),
		j("anime/Sub/ep1.mkv"),
		"  "+j("anime/Sub/ep1.ass")+" .ass",
		j("anime/ep1.mkv"),
		j("show/ep1.mkv"),
		"  "+j("show/Subtitles/ep1.en.srt")+" .en.srt",
		j("show/ep2.mkv"),
		"song.flac",
	)
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("recursive Walk =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	// The sidecars from Subs are not other files.
	checkOthers(t, others,
		"Subs/deeper/Movie.2020.de.srt",
		"Subs/notes.nfo",
		"Subs/song.lrc",
		"anime/Sub/English.srt",
		"show/Subtitles/English.srt",
	)
}

func TestWalkVobSubAndText(t *testing.T) {
	const (
		vobsub   = "\x00\x00\x01\xba\x44\x00\x04\x00"
		microDVD = "{0}{25}Hello\n{26}{50}World\n"
		mpl2     = "[0][25]Hello\n[26][50]World\n"
	)
	src := t.TempDir()
	write(t, src, "Movie.mkv", 10)
	writeData(t, src, "Movie.en.idx", "# VobSub index file, v7\n")
	writeData(t, src, "Movie.en.sub", vobsub)
	writeData(t, src, "Movie.de.idx", "# VobSub index file, v7\n") // no .sub
	writeData(t, src, "Movie.fr.sub", vobsub)                      // no .idx
	writeData(t, src, "Movie.it.sub", microDVD)                    // text needs no .idx
	writeData(t, src, "Movie.nl.SUB", vobsub)                      // the extension can be upper case
	writeData(t, src, "Movie.nl.IDX", "# VobSub index file, v7\n")
	writeData(t, src, "Movie.txt", microDVD)
	writeData(t, src, "Movie.info.txt", "Ripped by someone. Enjoy!\n")
	writeData(t, src, "Subs/English.idx", "# VobSub index file, v7\n")
	writeData(t, src, "Subs/English.sub", vobsub)
	writeData(t, src, "Subs/Polish.txt", mpl2)
	writeData(t, src, "Subs/readme.txt", "Thanks.\n")
	write(t, src, "song.flac", 10)
	writeData(t, src, "song.txt", microDVD) // lyrics for Jellyfin, not subtitles

	got, others, err := Walk(Options{Source: src, Dest: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	j := filepath.FromSlash
	const noIdx = "VobSub data without its .idx file; jellybot moves the two only together"
	want := []string{
		"Movie.mkv",
		"  Movie.en.idx .en.idx",
		"  Movie.en.sub .en.sub",
		"  Movie.it.sub .it.sub",
		"  Movie.nl.IDX .nl.IDX",
		"  Movie.nl.SUB .nl.SUB",
		"  " + j("Subs/English.idx") + " .English.idx",
		"  " + j("Subs/English.sub") + " .English.sub",
		"  ⚠ Movie.de.idx: VobSub index without its .sub file; jellybot moves the two only together",
		"  ⚠ Movie.fr.sub: " + noIdx,
		"  ⚠ Movie.txt: MicroDVD subtitles in a .txt file: install ffmpeg to convert it (Jellyfin does not read .txt subtitles)",
		"  ⚠ " + j("Subs/Polish.txt") + ": MPL2 subtitles in a .txt file: install ffmpeg to convert it (Jellyfin does not read .txt subtitles)",
		"song.flac",
	}
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("Walk =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	// The files with warnings are not other files.
	checkOthers(t, others, "Movie.info.txt", "song.txt")
}

func TestWalkTextSubtitles(t *testing.T) {
	const (
		microDVD = "{0}{25}Hello\n{26}{50}World\n"
		cp1250   = "{0}{25}Za\xbf\xf3\xb3\xe6\n{26}{50}World\n"
		mpl2     = "[0][25]Hello\n[26][50]World\n"
		subRip   = "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n2\n00:00:03,000 --> 00:00:04,000\nWorld\n"
		tmPlayer = "00:00:01:Hello\n00:00:03:World\n"
		other    = "MicroDVD subtitles in a .txt file; jellybot leaves it, because it would get the name of "
	)
	src := t.TempDir()
	write(t, src, "Movie.mkv", 10)
	writeData(t, src, "Movie.pl.txt", microDVD)
	writeData(t, src, "Movie.en.txt", subRip)
	writeData(t, src, "Movie.cs.txt", cp1250)
	writeData(t, src, "Movie.de.TXT", tmPlayer) // the extension can be upper case
	writeData(t, src, "Movie.txt", microDVD)
	writeData(t, src, "Movie.srt", subRip) // takes the name of Movie.txt
	writeData(t, src, "Movie.fr.txt", microDVD)
	writeData(t, src, "Movie.FR.srt", subRip) // the same name on a case-insensitive filesystem
	writeData(t, src, "Movie.IT.txt", microDVD)
	writeData(t, src, "Movie.it.srt", subRip)
	writeData(t, src, "Subs/Polish.txt", mpl2)

	got, _, err := Walk(Options{Source: src, Dest: t.TempDir(), Subtitles: &subconv.Converter{}})
	if err != nil {
		t.Fatal(err)
	}
	j := filepath.FromSlash
	want := []string{
		"Movie.mkv",
		"  Movie.FR.srt .FR.srt",
		"  Movie.de.TXT .de.srt (TMPlayer)",
		"  Movie.en.txt .en.srt (SubRip)",
		"  Movie.it.srt .it.srt",
		"  Movie.pl.txt .pl.srt (MicroDVD)",
		"  Movie.srt .srt",
		"  " + j("Subs/Polish.txt") + " .Polish.srt (MPL2)",
		"  ⚠ Movie.IT.txt: " + other + "Movie.it.srt",
		"  ⚠ Movie.cs.txt: MicroDVD subtitles in a non-UTF-8 .txt file: convert it to .srt (Jellyfin does not read .txt subtitles)",
		"  ⚠ Movie.fr.txt: " + other + "Movie.FR.srt",
		"  ⚠ Movie.txt: " + other + "Movie.srt",
	}
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("Walk =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}

	// Without ffmpeg, SubRip needs only the new extension.
	got, _, err = Walk(Options{Source: src, Dest: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if g := rels(got); !slices.Contains(g, "  Movie.en.txt .en.srt (SubRip)") ||
		!slices.Contains(g, "  ⚠ Movie.pl.txt: MicroDVD subtitles in a .txt file: install ffmpeg to convert it (Jellyfin does not read .txt subtitles)") {
		t.Fatalf("Walk without ffmpeg =\n%s", strings.Join(g, "\n"))
	}
}

func TestRunConvertsSubtitles(t *testing.T) {
	conv := subconv.Find()
	if conv == nil {
		t.Skip("ffmpeg or ffprobe is not in PATH")
	}
	src, dst := t.TempDir(), t.TempDir()
	// A video of 25 frames per second, for the MicroDVD subtitles.
	cmd := exec.Command(conv.FFmpeg, "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=black:s=16x16:r=25:d=1", //nolint:gosec // the test's own ffmpeg
		"-c:v", "ffv1", filepath.Join(src, "m.mkv"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	const subRip = "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n2\n00:00:03,000 --> 00:00:04,000\nWorld\n"
	writeData(t, src, "m.pl.txt", "{25}{50}Witaj\n{75}{100}świecie\n")
	writeData(t, src, "m.en.txt", subRip)
	rows, _, err := Walk(Options{Source: src, Dest: dst, Subtitles: conv})
	if err != nil {
		t.Fatal(err)
	}

	p := NewPlan(Options{Source: src, Dest: dst, Subtitles: conv}, jellyfin.DefaultLayout, 1)
	for _, r := range rows {
		p.Handle(Found{Gen: 1, Row: r})
	}
	p.Handle(Identified{Gen: 1, Rel: "m.mkv", Result: ident.Result{Identity: movie("M", 2000, 1)}})
	Run(context.Background(), &fsop.Applier{Mode: fsop.Move}, nil, p.Ops(), func(ApplyProgress) {}, func(d OpDone) {
		if d.Err != nil {
			t.Errorf("Run: %+v", d)
		}
	})

	base := filepath.Join(dst, "Movies", "M (2000) [tmdbid-1]", "M (2000) [tmdbid-1]")
	if got := string(mustRead(t, base+".pl.srt")); got != "1\n00:00:01,000 --> 00:00:02,000\nWitaj\n\n2\n00:00:03,000 --> 00:00:04,000\nświecie\n\n" {
		t.Fatalf("converted subtitles = %q", got)
	}
	if got := string(mustRead(t, base+".en.srt")); got != subRip {
		t.Fatalf("renamed subtitles = %q", got)
	}
	for _, name := range []string{"m.mkv", "m.pl.txt", "m.en.txt"} {
		if _, err := os.Stat(filepath.Join(src, name)); err == nil {
			t.Errorf("%s is still in the source", name)
		}
	}
}

func TestLooseSuffix(t *testing.T) {
	for name, want := range map[string]string{
		"English.srt":        ".English.srt",
		"2_English.srt":      ".2.English.srt",
		"12_Brazilian.ass":   ".12.Brazilian.ass",
		"English_SDH.srt":    ".English_SDH.srt",
		"_English.srt":       "._English.srt",
		"English (SDH).srt":  ".English (SDH).srt",
		"en.forced.srt":      ".en.forced.srt",
		"2_English.forced.s": ".2.English.forced.s",
	} {
		if got := looseSuffix(name); got != want {
			t.Errorf("looseSuffix(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestWalkAlbumImages(t *testing.T) {
	src := t.TempDir()
	write(t, src, "A/01.flac", 10)
	write(t, src, "A/02.flac", 10)
	write(t, src, "A/cover.jpg", 10)
	write(t, src, "A/Folder.PNG", 10)
	write(t, src, "A/fanart.jpg", 10)
	write(t, src, "A/fanart-1.jpg", 10)
	write(t, src, "A/cdart.png", 10)
	write(t, src, "A/front.jpg", 10)  // Jellyfin does not read this name
	write(t, src, "A/back.jpg", 10)   // nor this one
	write(t, src, "A/default.jpg", 0) // nor an empty image
	write(t, src, "A/.cover.jpg", 10)
	// A multi-disc album has its images in the parent of the disc folders.
	write(t, src, "B/CD1/01.flac", 10)
	write(t, src, "B/CD2/01.flac", 10)
	write(t, src, "B/cover.jpg", 10)
	// The images of a disc folder with a cover go first.
	write(t, src, "C/Disc 1/01.flac", 10)
	write(t, src, "C/Disc 1/cover.jpg", 10)
	write(t, src, "C/Disc 2/01.flac", 10)
	// A parent with audio files of its own is an album of its own.
	write(t, src, "D/01.flac", 10)
	write(t, src, "D/CD1/01.flac", 10)
	write(t, src, "D/folder.jpg", 10)
	// A disc folder without a cover has the images of its parent, if
	// the parent has images, or its own.
	write(t, src, "G/CD1/01.flac", 10)
	write(t, src, "G/CD1/cdart.png", 10)
	write(t, src, "G/CD2/01.flac", 10)
	write(t, src, "G/cover.jpg", 10)
	write(t, src, "H/CD1/01.flac", 10)
	write(t, src, "H/CD1/cdart.png", 10)
	write(t, src, "H/CD2/01.flac", 10)
	write(t, src, "H/notes.txt", 10)
	// Only audio files have album images.
	write(t, src, "E/movie.mkv", 10)
	write(t, src, "E/folder.jpg", 10)
	// The parent of a folder that is not a disc folder is not its album.
	write(t, src, "F/Live/01.flac", 10)
	write(t, src, "F/cover.jpg", 10)

	got, others, err := Walk(Options{Source: src, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	j := filepath.Join
	want := []string{
		j("A", "01.flac"),
		"  image " + j("A", "Folder.PNG"),
		"  image " + j("A", "cdart.png"),
		"  image " + j("A", "cover.jpg"),
		"  image " + j("A", "fanart-1.jpg"),
		"  image " + j("A", "fanart.jpg"),
		j("A", "02.flac"),
		"  image " + j("A", "Folder.PNG"),
		"  image " + j("A", "cdart.png"),
		"  image " + j("A", "cover.jpg"),
		"  image " + j("A", "fanart-1.jpg"),
		"  image " + j("A", "fanart.jpg"),
		j("B", "CD1", "01.flac"),
		"  image " + j("B", "cover.jpg"),
		j("B", "CD2", "01.flac"),
		"  image " + j("B", "cover.jpg"),
		j("C", "Disc 1", "01.flac"),
		"  image " + j("C", "Disc 1", "cover.jpg"),
		j("C", "Disc 2", "01.flac"),
		j("D", "01.flac"),
		"  image " + j("D", "folder.jpg"),
		j("D", "CD1", "01.flac"),
		j("E", "movie.mkv"),
		j("F", "Live", "01.flac"),
		j("G", "CD1", "01.flac"),
		"  image " + j("G", "cover.jpg"),
		j("G", "CD2", "01.flac"),
		"  image " + j("G", "cover.jpg"),
		j("H", "CD1", "01.flac"),
		"  image " + j("H", "CD1", "cdart.png"),
		j("H", "CD2", "01.flac"),
	}
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("Walk =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	checkOthers(t, others, "A/back.jpg", "A/default.jpg", "A/front.jpg", "E/folder.jpg", "F/cover.jpg", "G/CD1/cdart.png", "H/notes.txt")

	// Without recursion, the images are those of the source.
	sub := filepath.Join(src, "B", "CD1")
	write(t, sub, "cover.jpg", 10)
	got, _, err = Walk(Options{Source: sub})
	if err != nil {
		t.Fatal(err)
	}
	if g := rels(got); !slices.Equal(g, []string{"01.flac", "  image cover.jpg"}) {
		t.Fatalf("Walk of a disc folder = %q", g)
	}
}

func TestWalkDVD(t *testing.T) {
	src := t.TempDir()
	write(t, src, "movie.mkv", 10)
	write(t, src, "tmdb:603/VIDEO_TS/VIDEO_TS.IFO", 10)
	write(t, src, "tmdb:603/VIDEO_TS/VTS_01_1.VOB", 20)
	write(t, src, "tmdb:603/VIDEO_TS/.hidden", 10)
	write(t, src, "tmdb:603/movie.nfo", 10)
	write(t, src, "deeper/tmdb:604/video_ts/vts_01_1.vob", 30)
	// Without a .vob file, Jellyfin does not play it.
	write(t, src, "NoVob/VIDEO_TS/VIDEO_TS.IFO", 10)
	// The folder of a DVD must be below the source root.
	write(t, src, "VIDEO_TS/VTS_01_1.VOB", 10)

	got, others, err := Walk(Options{Source: src, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	j := filepath.Join
	want := []string{
		j("deeper", "tmdb:604", "video_ts"),
		"  part " + j("deeper", "tmdb:604", "video_ts", "vts_01_1.vob"),
		"movie.mkv",
		j("tmdb:603", "VIDEO_TS"),
		"  part " + j("tmdb:603", "VIDEO_TS", "VIDEO_TS.IFO"),
		"  part " + j("tmdb:603", "VIDEO_TS", "VTS_01_1.VOB"),
	}
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("Walk =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	if r := got[2]; r.Kind != media.DVD || r.Size != 30 || r.Choice != -1 {
		t.Fatalf("DVD row = %+v", r)
	}
	checkOthers(t, others, "NoVob/VIDEO_TS/VIDEO_TS.IFO", "VIDEO_TS/VTS_01_1.VOB", "tmdb:603/movie.nfo")

	// Without recursion, Walk finds the DVDs whose folders are in the source.
	got, others, err = Walk(Options{Source: src})
	if err != nil {
		t.Fatal(err)
	}
	want = []string{
		"movie.mkv",
		j("tmdb:603", "VIDEO_TS"),
		"  part " + j("tmdb:603", "VIDEO_TS", "VIDEO_TS.IFO"),
		"  part " + j("tmdb:603", "VIDEO_TS", "VTS_01_1.VOB"),
	}
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("Walk without recursion =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	checkOthers(t, others)
}

func TestIsDiscFolder(t *testing.T) {
	for name, want := range map[string]bool{
		"CD1":              true,
		"cd 2":             true,
		"Disc 1":           true,
		"Disc1":            true,
		"DISK.02":          true,
		"(Disc 3) Bonus":   true,
		"CD 1 - Live":      true,
		"Vol. 2":           true,
		"Volume 3":         true,
		"Part 1":           true,
		"Act-2":            true,
		"Digital Media 01": true,
		"CD":               false,
		"Disc One":         false,
		"Discography":      false,
		"CD1of2":           false,
		"Bonus":            false,
		"":                 false,
	} {
		if got := isDiscFolder(name); got != want {
			t.Errorf("isDiscFolder(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestWalk(t *testing.T) {
	src := t.TempDir()
	write(t, src, "the other movie with Mace Windu.mkv", 10)
	write(t, src, "the other movie with Mace Windu.en.srt", 10)
	write(t, src, "the other movie with Mace Windu.en.forced.srt", 10)
	write(t, src, "song.flac", 10)
	write(t, src, "song.lrc", 10)
	write(t, src, "a.mkv", 10)
	write(t, src, "a.b.mkv", 10)
	write(t, src, "a.b.srt", 10) // belongs to a.b.mkv, the longer match
	write(t, src, "orphan.srt", 10)
	write(t, src, "notes.txt", 10)
	write(t, src, ".hidden.mkv", 10)
	write(t, src, "sub/ep1 lol.mkv", 10)
	write(t, src, "sub/info.nfo", 10)
	write(t, src, ".git/x.mkv", 10)
	write(t, src, "library/Movies/x.mkv", 10)

	got, others, err := Walk(Options{Source: src, Dest: filepath.Join(src, "library")})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"a.b.mkv",
		"  a.b.srt .srt",
		"a.mkv",
		"song.flac",
		"  song.lrc .lrc",
		"the other movie with Mace Windu.mkv",
		"  the other movie with Mace Windu.en.forced.srt .en.forced.srt",
		"  the other movie with Mace Windu.en.srt .en.srt",
	}
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("Walk =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	checkOthers(t, others, "notes.txt", "orphan.srt")

	got, others, err = Walk(Options{Source: src, Dest: filepath.Join(src, "library"), Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	want = append(want[:5:5], filepath.Join("sub", "ep1 lol.mkv"))
	want = append(want,
		"the other movie with Mace Windu.mkv",
		"  the other movie with Mace Windu.en.forced.srt .en.forced.srt",
		"  the other movie with Mace Windu.en.srt .en.srt",
	)
	if g := rels(got); !slices.Equal(g, want) {
		t.Fatalf("recursive Walk =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	// Not the hidden files or the destination.
	checkOthers(t, others, "notes.txt", "orphan.srt", "sub/info.nfo")
}

func movie(title string, year, tmdbID int) *ident.Identity {
	return &ident.Identity{Kind: ident.KindMovie, Title: title, Year: year, TMDBID: tmdbID}
}

func track(artist, album string, n int) *ident.Identity {
	return &ident.Identity{Kind: ident.KindTrack, Artist: artist, Album: album, TrackTitle: fmt.Sprintf("Track %d", n), Track: n}
}

func newPlan(t *testing.T, src, dst string, rows ...Row) *Plan {
	t.Helper()
	p := NewPlan(Options{Source: src, Dest: dst}, jellyfin.DefaultLayout, 1)
	for _, r := range rows {
		r.Choice = -1
		p.Handle(Found{Gen: 1, Row: r})
	}
	return p
}

func TestPlanNoName(t *testing.T) {
	p := newPlan(t, t.TempDir(), t.TempDir(), Row{Rel: "long.mkv", Size: 10})
	p.Handle(Identified{Gen: 1, Rel: "long.mkv", Result: ident.Result{Identity: movie(strings.Repeat("x", 300), 2000, 1)}})
	r := p.Row("long.mkv")
	if r.Status != StatusNoName || r.Included() || !strings.HasPrefix(r.Text(), "✗ cannot rename: ") {
		t.Fatalf("row = %v %q", r.Status, r.Text())
	}
}

func TestPlanDestinations(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	p := newPlan(t, src, dst,
		Row{Rel: "matrix.mkv", Size: 10, Sidecars: []Sidecar{{Rel: "matrix.en.srt", Suffix: ".en.srt", Size: 3}}},
		Row{Rel: "home.mp4", Size: 20},
		Row{Rel: "which.mkv", Size: 30},
		Row{Rel: "dup1.mkv", Size: 40},
		Row{Rel: "dup2.mkv", Size: 50},
	)

	if p.Handle(Identified{Gen: 2, Rel: "matrix.mkv"}) {
		t.Fatal("handled an event of another generation")
	}

	p.Handle(Progress{Gen: 1, Rel: "matrix.mkv", Stage: ident.StageHashing})
	if r := p.Row("matrix.mkv"); r.State != StateWorking || r.Text() != "hashing…" {
		t.Fatalf("row = %+v, text %q", r, r.Text())
	}

	p.Handle(Identified{Gen: 1, Rel: "matrix.mkv", Result: ident.Result{Identity: movie("The Matrix", 1999, 603)}})
	p.Handle(Identified{Gen: 1, Rel: "home.mp4", Result: ident.Result{Reason: "OpenSubtitles: no match"}})
	p.Handle(Identified{Gen: 1, Rel: "which.mkv", Result: ident.Result{Candidates: []ident.Identity{
		*movie("The Matrix", 1999, 603), *movie("The Matrix Reloaded", 2003, 604),
	}}})
	p.Handle(Identified{Gen: 1, Rel: "dup1.mkv", Result: ident.Result{Identity: movie("Alien", 1979, 348)}})
	p.Handle(Identified{Gen: 1, Rel: "dup2.mkv", Result: ident.Result{Identity: movie("Alien", 1979, 348)}})

	matrix := p.Row("matrix.mkv")
	wantDest := filepath.FromSlash("Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603].mkv")
	if matrix.Status != StatusReady || matrix.Dest != wantDest {
		t.Fatalf("matrix = %v %q", matrix.Status, matrix.Dest)
	}
	if home := p.Row("home.mp4"); home.Status != StatusNone || home.Text() != "✗ unmatched: OpenSubtitles: no match" {
		t.Fatalf("home = %v %q", home.Status, home.Text())
	}
	if which := p.Row("which.mkv"); which.Status != StatusNone || which.Text() != "⚠ ambiguous (2 candidates)" {
		t.Fatalf("which = %v %q", which.Status, which.Text())
	}
	for _, rel := range []string{"dup1.mkv", "dup2.mkv"} {
		if r := p.Row(rel); r.Status != StatusConflict || !strings.HasPrefix(r.Note, "same destination as ") {
			t.Fatalf("%s = %v %q", rel, r.Status, r.Note)
		}
	}

	// u sends an unmatched row to Unidentified.
	home := p.Row("home.mp4")
	home.Unidentified = true
	p.Recompute()
	if home.Status != StatusReady || home.Dest != filepath.Join("Unidentified", "home.mp4") || home.Text() != "→ "+home.Dest {
		t.Fatalf("home = %v %q %q", home.Status, home.Dest, home.Text())
	}

	// c selects the second candidate, which then has the same
	// destination as nothing else.
	which := p.Row("which.mkv")
	which.Choice = 1
	p.Recompute()
	if which.Status != StatusReady || !strings.Contains(which.Dest, "The Matrix Reloaded (2003)") {
		t.Fatalf("which = %v %q", which.Status, which.Dest)
	}
	// The first candidate collides with matrix.mkv.
	which.Choice = 0
	p.Recompute()
	if which.Status != StatusConflict || matrix.Status != StatusConflict {
		t.Fatalf("which = %v, matrix = %v", which.Status, matrix.Status)
	}
	// Skipping one of them solves the conflict.
	which.Skip = true
	p.Recompute()
	if matrix.Status != StatusReady {
		t.Fatalf("matrix = %v %q", matrix.Status, matrix.Note)
	}

	// Skipping dup2 solves the other conflict.
	p.Row("dup2.mkv").Skip = true
	p.Recompute()

	ops := p.Ops()
	var got []string
	for _, op := range ops {
		r1, _ := filepath.Rel(src, op.Src)
		r2, _ := filepath.Rel(dst, op.Dst)
		got = append(got, r1+" → "+r2)
	}
	// Ops follow the order of the rows, which is the order of the Found
	// events (Walk sorts them).
	want := []string{
		"matrix.mkv → " + wantDest,
		"matrix.en.srt → " + filepath.FromSlash("Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603].en.srt"),
		"home.mp4 → " + filepath.Join("Unidentified", "home.mp4"),
		"dup1.mkv → " + filepath.FromSlash("Movies/Alien (1979) [tmdbid-348]/Alien (1979) [tmdbid-348].mkv"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Ops =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	c := p.Counts()
	if c.Total != 5 || c.Matched != 3 || c.Ambiguous != 1 || c.Unmatched != 1 || c.Ready != 3 || c.ReadyBytes != 10+3+20+40 || c.Conflicts != 0 {
		t.Fatalf("Counts = %+v", c)
	}
}

func TestPlanSidecarCollision(t *testing.T) {
	p := newPlan(t, t.TempDir(), t.TempDir(), Row{Rel: "m.mkv", Size: 10, Sidecars: []Sidecar{
		{Rel: "m.en.srt", Suffix: ".en.srt", Size: 1},
		{Rel: filepath.Join("Subs", "m.en.srt"), Suffix: ".en.srt", Size: 1},
	}})
	p.Handle(Identified{Gen: 1, Rel: "m.mkv", Result: ident.Result{Identity: movie("M", 2000, 1)}})
	r := p.Row("m.mkv")
	if r.Status != StatusConflict || r.Note != "two sidecars go to M (2000) [tmdbid-1].en.srt" || len(p.Ops()) != 0 {
		t.Fatalf("row = %v %q", r.Status, r.Note)
	}
}

func TestPlanParts(t *testing.T) {
	p := newPlan(t, t.TempDir(), t.TempDir(),
		Row{Rel: "tmdb:603:part1.mkv", Size: 10, Sidecars: []Sidecar{{Rel: "tmdb:603:part1.en.srt", Suffix: ".en.srt", Size: 1}}},
		Row{Rel: "tmdb:603:part2.mkv", Size: 10},
	)
	for i, rel := range []string{"tmdb:603:part1.mkv", "tmdb:603:part2.mkv"} {
		id := movie("The Matrix", 1999, 603)
		id.Part = i + 1
		p.Handle(Identified{Gen: 1, Rel: rel, Result: ident.Result{Identity: id}})
	}

	dir := filepath.Join("Movies", "The Matrix (1999) [tmdbid-603]")
	want := map[string]string{
		"tmdb:603:part1.mkv":    filepath.Join(dir, "The Matrix (1999) [tmdbid-603]-part1.mkv"),
		"tmdb:603:part1.en.srt": filepath.Join(dir, "The Matrix (1999) [tmdbid-603]-part1.en.srt"),
		"tmdb:603:part2.mkv":    filepath.Join(dir, "The Matrix (1999) [tmdbid-603]-part2.mkv"),
	}
	got := map[string]string{}
	for _, op := range p.Ops() {
		got[op.Src] = op.Dst
	}
	if len(got) != len(want) {
		t.Fatalf("ops = %v", got)
	}
	for rel, dst := range want {
		if g := got[filepath.Join(p.Opts.Source, rel)]; g != filepath.Join(p.Opts.Dest, dst) {
			t.Errorf("%s → %q, want %q", rel, g, dst)
		}
	}
}

func TestPlanWarnings(t *testing.T) {
	p := newPlan(t, t.TempDir(), t.TempDir(),
		Row{Rel: "a.mkv", Size: 10, Warnings: []Warning{{Rel: "a.txt", Text: "convert it"}}},
		Row{Rel: "b.mkv", Size: 10, Warnings: []Warning{{Rel: "b.idx", Text: "no .sub"}, {Rel: "b.txt", Text: "convert it"}}},
	)
	p.Handle(Identified{Gen: 1, Rel: "a.mkv", Result: ident.Result{Identity: movie("A", 2000, 1)}})
	p.Handle(Identified{Gen: 1, Rel: "b.mkv", Result: ident.Result{Reason: "no match"}})

	if c := p.Counts(); c.Warnings != 3 || c.ReadyWarnings != 1 {
		t.Fatalf("Counts = %+v", c)
	}
	var b strings.Builder
	if err := p.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"    ⚠ a.txt: convert it\n", "    ⚠ b.idx: no .sub\n", ", 0 conflicts, 3 warnings; 1 ready"} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("WriteText lacks %q:\n%s", want, b.String())
		}
	}

	// A skipped row does not count.
	p.Row("b.mkv").Skip = true
	if c := p.Counts(); c.Warnings != 1 {
		t.Fatalf("Counts = %+v", c)
	}
}

func TestPlanAlbumImages(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	images := func(rels ...string) []AlbumImage {
		var out []AlbumImage
		for _, rel := range rels {
			write(t, src, rel, 10)
			out = append(out, AlbumImage{Rel: rel, Size: 10})
		}
		return out
	}
	a := images("A/cover.jpg", "A/fanart.jpg")
	mixed := images("M/cover.jpg")
	p1, p2 := images("P/cover.jpg"), images("P2/cover.jpg")
	present := images("S/cover.jpg")
	other := images("T/cover.jpg")
	var rows []Row
	for rel, cs := range map[string][]AlbumImage{
		"A/00.flac": a, "A/01.flac": a, "A/02.flac": a,
		"M/1.flac": mixed, "M/2.flac": mixed,
		"P/1.flac": p1, "P2/2.flac": p2,
		"S/1.flac": present, "T/1.flac": other,
	} {
		write(t, src, rel, 10)
		rows = append(rows, Row{Rel: rel, Size: 10, Kind: media.Audio, AlbumImages: cs})
	}
	slices.SortFunc(rows, func(x, y Row) int { return strings.Compare(x.Rel, y.Rel) })
	p := newPlan(t, src, dst, rows...)
	// An unmatched track of the album does not count.
	p.Handle(Identified{Gen: 1, Rel: "A/00.flac", Result: ident.Result{Reason: "no match"}})
	p.Handle(Identified{Gen: 1, Rel: "A/01.flac", Result: ident.Result{Identity: track("X", "A", 1)}})
	p.Handle(Identified{Gen: 1, Rel: "A/02.flac", Result: ident.Result{Identity: track("X", "A", 2)}})
	p.Handle(Identified{Gen: 1, Rel: "M/1.flac", Result: ident.Result{Identity: track("X", "M1", 1)}})
	p.Handle(Identified{Gen: 1, Rel: "M/2.flac", Result: ident.Result{Identity: track("X", "M2", 2)}})
	p.Handle(Identified{Gen: 1, Rel: "P/1.flac", Result: ident.Result{Identity: track("X", "P", 1)}})
	p.Handle(Identified{Gen: 1, Rel: "P2/2.flac", Result: ident.Result{Identity: track("X", "P", 2)}})
	p.Handle(Identified{Gen: 1, Rel: "S/1.flac", Result: ident.Result{Identity: track("X", "S", 1)}})
	p.Handle(Identified{Gen: 1, Rel: "T/1.flac", Result: ident.Result{Identity: track("X", "T", 1)}})
	// The library has the cover of S, and another cover for T.
	sDir, tDir := filepath.Join("Music", "X", "S"), filepath.Join("Music", "X", "T")
	writeData(t, dst, filepath.Join(sDir, "cover.jpg"), string(mustRead(t, filepath.Join(src, "S", "cover.jpg"))))
	write(t, dst, filepath.Join(tDir, "cover.jpg"), 20)
	p.Recompute()

	text := func(r *Row) []string {
		var out []string
		for _, c := range r.Images {
			out = append(out, c.Rel+" → "+c.Dest+c.Note)
		}
		return out
	}
	aDir := filepath.Join("Music", "X", "A")
	for rel, want := range map[string][]string{
		"A/00.flac": nil,
		"A/01.flac": {
			filepath.Join("A", "cover.jpg") + " → " + filepath.Join(aDir, "cover.jpg"),
			filepath.Join("A", "fanart.jpg") + " → " + filepath.Join(aDir, "fanart.jpg"),
		},
		"A/02.flac": nil,
		"M/1.flac":  {filepath.Join("M", "cover.jpg") + " → its tracks go to 2 albums"},
		"M/2.flac":  nil,
		"P/1.flac":  {filepath.Join("P", "cover.jpg") + " → " + filepath.Join("Music", "X", "P", "cover.jpg")},
		"P2/2.flac": {filepath.Join("P2", "cover.jpg") + " → same destination as " + filepath.Join("P", "cover.jpg")},
		"S/1.flac":  nil,
		"T/1.flac":  {filepath.Join("T", "cover.jpg") + " → a different file is at " + filepath.Join(tDir, "cover.jpg")},
	} {
		if got := text(p.Row(rel)); !slices.Equal(got, want) {
			t.Errorf("images of %s = %q, want %q", rel, got, want)
		}
	}
	c := p.Counts()
	if c.Ready != 8 || c.ReadyBytes != 8*10+3*10 || c.Warnings != 3 || c.ReadyWarnings != 3 {
		t.Fatalf("Counts = %+v", c)
	}
	var b bytes.Buffer
	if err := p.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\n    ↳ " + filepath.Join("A", "cover.jpg") + " → " + filepath.Join(aDir, "cover.jpg") + "\n",
		"\n    ⚠ " + filepath.Join("M", "cover.jpg") + ": its tracks go to 2 albums\n",
		"3 warnings",
	} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("WriteText lacks %q:\n%s", want, b.String())
		}
	}

	// When the first track is skipped, the images go with the next one.
	p.Row("A/01.flac").Skip = true
	p.Recompute()
	if got := text(p.Row("A/02.flac")); len(got) != 2 || len(p.Row("A/01.flac").Images) != 0 {
		t.Fatalf("images after skip = %q", got)
	}
	// A skipped track does not count: the album has one directory.
	p.Handle(Identified{Gen: 1, Rel: "M/1.flac", Result: ident.Result{Identity: track("X", "M1", 1)}})
	p.Row("M/2.flac").Skip = true
	p.Recompute()
	if got := text(p.Row("M/1.flac")); !slices.Equal(got, []string{filepath.Join("M", "cover.jpg") + " → " + filepath.Join("Music", "X", "M1", "cover.jpg")}) {
		t.Fatalf("images of M = %q", got)
	}

	// The images go after the track. Then they are done, even though
	// another track of the album is ready (and their source is gone).
	var ops []string
	for _, op := range p.Ops() {
		if op.Row.Rel == "A/02.flac" {
			ops = append(ops, filepath.Base(op.Src))
		}
	}
	if !slices.Equal(ops, []string{"02.flac", "cover.jpg", "fanart.jpg"}) {
		t.Fatalf("ops of A/02.flac = %q", ops)
	}
	fanart := mustRead(t, filepath.Join(src, "A", "fanart.jpg"))
	var results []OpDone
	Run(context.Background(), &fsop.Applier{Mode: fsop.Move}, nil, p.Ops(), func(ApplyProgress) {},
		func(d OpDone) { results = append(results, d); p.Applied(d) })
	for _, d := range results {
		if d.Err != nil {
			t.Fatalf("Run: %+v", d)
		}
	}
	if !bytes.Equal(mustRead(t, filepath.Join(dst, aDir, "fanart.jpg")), fanart) {
		t.Fatal("fanart.jpg was not moved")
	}
	p.Row("A/01.flac").Skip = false
	p.InvalidateDisk()
	p.Recompute()
	if got := p.Row("A/01.flac"); !got.Included() || len(got.Images) != 0 {
		t.Fatalf("A/01.flac after apply = %+v", got)
	}
	if got := text(p.Row("A/02.flac")); len(got) != 2 {
		t.Fatalf("images of the applied track = %q", got)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // test paths
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPlanDisk(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, src, "same.mkv", 200_000)
	write(t, src, "different.mkv", 200_000)
	write(t, src, "sidecar.mkv", 10)
	write(t, src, "sidecar.en.srt", 10)

	p := newPlan(t, src, dst,
		Row{Rel: "same.mkv", Size: 200_000},
		Row{Rel: "different.mkv", Size: 200_000},
		Row{Rel: "sidecar.mkv", Size: 10, Sidecars: []Sidecar{{Rel: "sidecar.en.srt", Suffix: ".en.srt", Size: 10}}},
	)
	ids := map[string]*ident.Identity{
		"same.mkv":      movie("Same", 2000, 1),
		"different.mkv": movie("Different", 2000, 2),
		"sidecar.mkv":   movie("Sidecar", 2000, 3),
	}
	for rel, id := range ids {
		dest, err := jellyfin.DefaultLayout.Path(*id, ".mkv")
		if err != nil {
			t.Fatal(err)
		}
		switch rel {
		case "same.mkv":
			data, _ := os.ReadFile(filepath.Join(src, rel)) //nolint:gosec // test paths
			write(t, dst, dest, 0)
			if err := os.WriteFile(filepath.Join(dst, dest), data, 0o600); err != nil { //nolint:gosec // test paths
				t.Fatal(err)
			}
		case "different.mkv":
			write(t, dst, dest, 200_000)
		case "sidecar.mkv":
			write(t, dst, jellyfin.SidecarPath(dest, ".en.srt"), 10)
		}
	}
	for rel, id := range ids {
		p.Handle(Identified{Gen: 1, Rel: rel, Result: ident.Result{Identity: id}})
	}

	if r := p.Row("same.mkv"); r.Status != StatusPresent {
		t.Fatalf("same = %v %q", r.Status, r.Note)
	}
	if r := p.Row("different.mkv"); r.Status != StatusConflict || !strings.HasPrefix(r.Note, "a different file is at") {
		t.Fatalf("different = %v %q", r.Status, r.Note)
	}
	if r := p.Row("sidecar.mkv"); r.Status != StatusConflict || !strings.HasSuffix(r.Note, ".en.srt") {
		t.Fatalf("sidecar = %v %q", r.Status, r.Note)
	}
	if len(p.Ops()) != 0 {
		t.Fatalf("Ops = %+v", p.Ops())
	}

	// After the file at the destination goes away and the disk check is
	// invalidated, the row is ready.
	if err := os.RemoveAll(filepath.Join(dst, "Movies", "Different (2000) [tmdbid-2]")); err != nil {
		t.Fatal(err)
	}
	p.Recompute()
	if r := p.Row("different.mkv"); r.Status != StatusConflict {
		t.Fatal("the disk check was not cached")
	}
	p.InvalidateDisk()
	p.Recompute()
	if r := p.Row("different.mkv"); r.Status != StatusReady {
		t.Fatalf("different = %v %q", r.Status, r.Note)
	}
}

func dvd(t *testing.T, src, rel string) Row {
	t.Helper()
	r := Row{Rel: rel, Kind: media.DVD}
	for i, name := range []string{"VIDEO_TS.IFO", "VTS_01_1.VOB"} {
		part := Part{Rel: filepath.Join(rel, name), Size: int64(100 * (i + 1))}
		write(t, src, part.Rel, int(part.Size))
		r.Parts = append(r.Parts, part)
		r.Size += part.Size
	}
	return r
}

func TestPlanDVD(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, src, "matrix.mkv", 10)
	p := newPlan(t, src, dst,
		dvd(t, src, "tmdb:603/VIDEO_TS"),
		dvd(t, src, "tmdb:604/VIDEO_TS"),
		dvd(t, src, filepath.Join("sub", "unknown", "VIDEO_TS")),
		dvd(t, src, "episode/VIDEO_TS"),
		Row{Rel: "matrix.mkv", Size: 10},
	)
	p.Handle(Identified{Gen: 1, Rel: "tmdb:603/VIDEO_TS", Result: ident.Result{Identity: movie("The Matrix", 1999, 603)}})
	p.Handle(Identified{Gen: 1, Rel: "tmdb:604/VIDEO_TS", Result: ident.Result{Identity: movie("The Matrix Reloaded", 2003, 604)}})
	p.Handle(Identified{Gen: 1, Rel: filepath.Join("sub", "unknown", "VIDEO_TS"), Result: ident.Result{Reason: "no name"}})
	p.Handle(Identified{Gen: 1, Rel: "episode/VIDEO_TS", Result: ident.Result{Identity: &ident.Identity{
		Kind: ident.KindEpisode, Title: "Breaking Bad", Year: 2008, TMDBID: 1396, Season: 1, Episode: 1}}})
	// A video of the same movie goes to the folder of the DVD, where
	// Jellyfin would not see it.
	p.Handle(Identified{Gen: 1, Rel: "matrix.mkv", Result: ident.Result{Identity: movie("The Matrix", 1999, 603)}})
	p.Row(filepath.Join("sub", "unknown", "VIDEO_TS")).Unidentified = true
	p.Recompute()

	reloaded := filepath.FromSlash("Movies/The Matrix Reloaded (2003) [tmdbid-604]/VIDEO_TS")
	for rel, want := range map[string]string{
		"tmdb:603/VIDEO_TS": "⚠ conflict: same folder as matrix.mkv",
		"matrix.mkv":        "⚠ conflict: same folder as the DVD tmdb:603/VIDEO_TS",
		"tmdb:604/VIDEO_TS": reloaded,
		filepath.Join("sub", "unknown", "VIDEO_TS"): "→ " + filepath.FromSlash("Unidentified/sub/unknown/VIDEO_TS"),
		"episode/VIDEO_TS":                          "✗ cannot rename: a DVD can only be a movie",
	} {
		if got := p.Row(rel).Text(); got != want {
			t.Errorf("%s → %q, want %q", rel, got, want)
		}
	}

	// A flat unidentified DVD keeps the name of its folder.
	p.Layout.FlatUnidentified = true
	p.Recompute()
	if got, want := p.Row(filepath.Join("sub", "unknown", "VIDEO_TS")).Dest, filepath.FromSlash("Unidentified/unknown/VIDEO_TS"); got != want {
		t.Errorf("flat unidentified DVD → %q, want %q", got, want)
	}

	// A DVD is one operation, with the names of its parts.
	p.Row("matrix.mkv").Skip = true
	p.Row(filepath.Join("sub", "unknown", "VIDEO_TS")).Skip = true
	p.Recompute()
	ops := p.Ops()
	if len(ops) != 2 || ops[0].Size != 300 || !slices.Equal(ops[0].Files, []string{"VIDEO_TS.IFO", "VTS_01_1.VOB"}) ||
		ops[0].Dst != filepath.Join(dst, filepath.FromSlash("Movies/The Matrix (1999) [tmdbid-603]/VIDEO_TS")) {
		t.Fatalf("ops = %+v", ops)
	}
	if c := p.Counts(); c.Ready != 2 || c.ReadyBytes != 600 {
		t.Fatalf("Counts = %+v", c)
	}
	Run(context.Background(), &fsop.Applier{Mode: fsop.Copy}, nil, ops, func(ApplyProgress) {}, func(d OpDone) {
		if d.Err != nil {
			t.Fatalf("Run: %+v", d)
		}
		p.Applied(d)
	})
	if r := p.Row("tmdb:604/VIDEO_TS"); !r.Applied || r.Text() != "✓ "+reloaded {
		t.Fatalf("applied DVD = %q", r.Text())
	}
	for _, name := range []string{"VIDEO_TS.IFO", "VTS_01_1.VOB"} {
		if !bytes.Equal(mustRead(t, filepath.Join(dst, reloaded, name)), mustRead(t, filepath.Join(src, "tmdb:604", "VIDEO_TS", name))) {
			t.Fatalf("%s differs", name)
		}
	}

	// The library has the DVD now, and another DVD where the next goes.
	p = newPlan(t, src, dst, dvd(t, src, "tmdb:604/VIDEO_TS"), dvd(t, src, "other/VIDEO_TS"))
	p.Handle(Identified{Gen: 1, Rel: "tmdb:604/VIDEO_TS", Result: ident.Result{Identity: movie("The Matrix Reloaded", 2003, 604)}})
	writeData(t, dst, filepath.FromSlash("Movies/Alien (1979) [tmdbid-348]/VIDEO_TS/VTS_01_1.VOB"), "another DVD")
	p.Handle(Identified{Gen: 1, Rel: "other/VIDEO_TS", Result: ident.Result{Identity: movie("Alien", 1979, 348)}})
	if got := p.Row("tmdb:604/VIDEO_TS").Text(); got != "= already in library: "+reloaded {
		t.Errorf("present DVD → %q", got)
	}
	if got, want := p.Row("other/VIDEO_TS").Text(), "⚠ conflict: a different folder is at "+filepath.FromSlash("Movies/Alien (1979) [tmdbid-348]/VIDEO_TS"); got != want {
		t.Errorf("other DVD → %q, want %q", got, want)
	}
}

func TestPlanFlatUnidentified(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	a, b := filepath.Join("a", "clip.mp4"), filepath.Join("b", "clip.mp4")
	sidecar := filepath.Join("a", "clip.en.srt")
	for _, rel := range []string{a, b, sidecar, "taken.mp4"} {
		write(t, src, rel, 10)
	}
	write(t, dst, filepath.Join("Unidentified", "taken.mp4"), 20)

	p := newPlan(t, src, dst,
		Row{Rel: a, Size: 10, Sidecars: []Sidecar{{Rel: sidecar, Suffix: ".en.srt", Size: 10}}},
		Row{Rel: b, Size: 10},
		Row{Rel: "taken.mp4", Size: 10},
	)
	p.Layout.FlatUnidentified = true
	for _, r := range p.Rows {
		p.Handle(Identified{Gen: 1, Rel: r.Rel, Result: ident.Result{Reason: "no match"}})
		r.Unidentified = true
	}
	p.Recompute()

	// Two files with the same name, and a different file on disk.
	for _, r := range p.Rows {
		if r.Status != StatusConflict {
			t.Fatalf("%s = %v %q", r.Rel, r.Status, r.Dest)
		}
	}
	if len(p.Ops()) != 0 {
		t.Fatalf("Ops = %+v", p.Ops())
	}

	p.Row(b).Skip = true
	p.Recompute()
	var got []string
	for _, op := range p.Ops() {
		rel, _ := filepath.Rel(dst, op.Dst)
		got = append(got, rel)
	}
	want := []string{filepath.Join("Unidentified", "clip.mp4"), filepath.Join("Unidentified", "clip.en.srt")}
	if !slices.Equal(got, want) {
		t.Fatalf("Ops = %q, want %q", got, want)
	}

	// With the directories, only the file on disk is in the way.
	p.Row(b).Skip = false
	p.Layout.FlatUnidentified = false
	p.Recompute()
	for _, rel := range []string{a, b} {
		if r := p.Row(rel); r.Status != StatusReady || r.Dest != filepath.Join("Unidentified", rel) {
			t.Fatalf("%s = %v %q", rel, r.Status, r.Dest)
		}
	}
}

func TestPlanInPlace(t *testing.T) {
	root := t.TempDir()
	rel := filepath.FromSlash("Movies/The Matrix (1999) [tmdbid-603]/The Matrix (1999) [tmdbid-603].mkv")
	write(t, root, rel, 10)

	p := newPlan(t, root, root, Row{Rel: rel, Size: 10})
	p.Handle(Identified{Gen: 1, Rel: rel, Result: ident.Result{Identity: movie("The Matrix", 1999, 603)}})
	if r := p.Row(rel); r.Status != StatusInPlace || len(p.Ops()) != 0 {
		t.Fatalf("row = %v %q", r.Status, r.Note)
	}
}

func TestScan(t *testing.T) {
	src := t.TempDir()
	write(t, src, "a.mkv", 200_000)
	write(t, src, "b.mkv", 200_000)
	write(t, src, "sub/c.mkv", 200_000)
	write(t, src, "a.nfo", 10)
	write(t, src, "sub/c.nfo", 10)

	s := providertest.Store(t)
	sc := &Scanner{Identifier: &ident.Identifier{Store: s}}
	opts := Options{Source: src, Dest: t.TempDir(), Jobs: 2}

	run := func(opts Options) *Plan {
		p := NewPlan(opts, jellyfin.DefaultLayout, 7)
		var mu sync.Mutex
		sc.Scan(context.Background(), 7, opts, func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			p.Handle(e)
		})
		return p
	}

	p := run(opts)
	if !p.Done || p.Err != nil || len(p.Rows) != 2 {
		t.Fatalf("plan: done %v, err %v, rows %d", p.Done, p.Err, len(p.Rows))
	}
	if c := p.Counts(); c.Others != 1 || p.Others[0] != "a.nfo" {
		t.Fatalf("others = %q, count %d", p.Others, c.Others)
	}
	var out strings.Builder
	if err := p.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	if want := "\n1 other file (not a media file, a sidecar, or an album image) stays in the source\n"; !strings.HasSuffix(out.String(), want) {
		t.Fatalf("WriteText =\n%s\nwant the suffix %q", out.String(), want)
	}
	for _, r := range p.Rows {
		// Without a TMDB key, videos are unmatched.
		if r.State != StateUnmatched || !strings.HasPrefix(r.Result.Reason, "no TMDB key") {
			t.Fatalf("row %s = %v %q", r.Rel, r.State, r.Result.Reason)
		}
	}

	opts.Recursive = true
	p = run(opts)
	if len(p.Rows) != 3 || p.Counts().Others != 2 {
		t.Fatalf("recursive rows = %d, others %q", len(p.Rows), p.Others)
	}
	out.Reset()
	if err := p.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	if want := "\n2 other files (not media files, sidecars, or album images) stay in the source\n"; !strings.HasSuffix(out.String(), want) {
		t.Fatalf("WriteText =\n%s\nwant the suffix %q", out.String(), want)
	}

	// A canceled scan stops and still reports Done.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var done bool
	sc.Scan(ctx, 1, opts, func(e Event) {
		if d, ok := e.(Done); ok {
			done = d.Err != nil
		}
	})
	if !done {
		t.Fatal("canceled scan did not report Done with an error")
	}
}

func TestHumanBytes(t *testing.T) {
	tests := map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 34_500_000_000: "32.1 GiB"}
	for n, want := range tests {
		if got := HumanBytes(n); got != want {
			t.Errorf("HumanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestPortion(t *testing.T) {
	const size = 50 << 30
	tests := []struct {
		size, done, total, want int64
	}{
		{size, 0, 2 * size, 0},
		{size, size, 2 * size, size / 2},
		{size, 2 * size, 2 * size, size},
		{size, 3 * size, 2 * size, size},
		{size, size, size, size},
		{10, 5, 0, 0},
		{0, 0, 0, 0},
	}
	for _, tt := range tests {
		if got := portion(tt.size, tt.done, tt.total); got != tt.want {
			t.Errorf("portion(%d, %d, %d) = %d, want %d", tt.size, tt.done, tt.total, got, tt.want)
		}
	}

	// The portion never goes back while a file of 50 GiB is copied.
	var last int64
	for done := int64(0); done <= 2*size; done += 1 << 20 {
		got := portion(size, done, 2*size)
		if got < last || got > size {
			t.Fatalf("portion at %d = %d, after %d", done, got, last)
		}
		last = got
	}
}

func TestRun(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, src, "matrix.mkv", 200_000)
	write(t, src, "matrix.en.srt", 100)
	write(t, src, "alien.mkv", 300)
	write(t, src, "alien.en.srt", 100)

	s := providertest.Store(t)
	p := newPlan(t, src, dst,
		Row{Rel: "alien.mkv", Size: 300, Sidecars: []Sidecar{{Rel: "alien.en.srt", Suffix: ".en.srt", Size: 100}}},
		Row{Rel: "matrix.mkv", Size: 200_000, Sidecars: []Sidecar{{Rel: "matrix.en.srt", Suffix: ".en.srt", Size: 100}}},
	)
	p.Handle(Identified{Gen: 1, Rel: "matrix.mkv", Result: ident.Result{Identity: movie("The Matrix", 1999, 603)}})
	p.Handle(Identified{Gen: 1, Rel: "alien.mkv", Result: ident.Result{Identity: movie("Alien", 1979, 348)}})

	// A memo for the source must follow the file.
	if err := s.PutStat(filepath.Join(src, "matrix.mkv"), store.StatEntry{Size: 200_000, OSHash: 42}); err != nil {
		t.Fatal(err)
	}

	// Remove alien.mkv after planning, so that its operation fails and
	// its sidecar is skipped.
	if err := os.Remove(filepath.Join(src, "alien.mkv")); err != nil {
		t.Fatal(err)
	}

	var progress []ApplyProgress
	var results []OpDone
	Run(context.Background(), &fsop.Applier{Mode: fsop.Copy}, s, p.Ops(),
		func(ap ApplyProgress) { progress = append(progress, ap) },
		func(d OpDone) { results = append(results, d); p.Applied(d) })

	if len(results) != 3 {
		t.Fatalf("results = %+v", results)
	}
	if results[0].Rel != "alien.mkv" || results[0].Err == nil {
		t.Fatalf("alien = %+v", results[0])
	}
	if results[1].Err != nil || results[2].Err != nil || !results[2].Sidecar {
		t.Fatalf("matrix = %+v %+v", results[1], results[2])
	}

	matrix := p.Row("matrix.mkv")
	if !matrix.Applied || matrix.ApplyErr != nil || !strings.HasPrefix(matrix.Text(), "✓ ") {
		t.Fatalf("matrix = %+v", matrix)
	}
	if alien := p.Row("alien.mkv"); alien.Applied || alien.ApplyErr == nil {
		t.Fatalf("alien = %+v", alien)
	}
	// The failed row stays ready, so that the user can try again.
	if c := p.Counts(); c.Ready != 1 {
		t.Fatalf("Counts.Ready = %d after apply, want 1", c.Ready)
	}

	for _, rel := range []string{"matrix.mkv", "matrix.en.srt"} {
		want, _ := os.ReadFile(filepath.Join(src, rel)) //nolint:gosec // test paths
		d := filepath.Join(dst, jellyfin.SidecarPath(matrix.Dest, strings.TrimPrefix(rel, "matrix")))
		got, err := os.ReadFile(d) //nolint:gosec // test paths
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: %v", d, err)
		}
	}
	if e, ok, _ := s.Stat(filepath.Join(dst, matrix.Dest)); !ok || e.OSHash != 42 {
		t.Fatalf("memo for the destination = %+v, %v", e, ok)
	}

	last := progress[len(progress)-1]
	if last.Total != 200_000+100+300+100 || last.Done > last.Total {
		t.Fatalf("last progress = %+v", last)
	}
}
