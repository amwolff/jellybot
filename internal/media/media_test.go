package media

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.senan.xyz/taglib"
)

func TestClassify(t *testing.T) {
	tests := map[string]Kind{
		"the other movie with Mace Windu.mkv": Video,
		"EP1.MP4":                             Video,
		"clip.flv":                            Video,
		"old.RMVB":                            Video,
		"recording.dvr-ms":                    Video,
		"tmdb:603.ISO":                        Video,
		"song.flac":                           Audio,
		"song.M4A":                            Audio,
		"movie.en.forced.srt":                 Sidecar,
		"track.lrc":                           Sidecar,
		"movie.nfo":                           Other,
		"cover.jpg":                           Other,
		"noext":                               Other,
	}
	for name, want := range tests {
		if got := Classify(name); got != want {
			t.Errorf("Classify(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestIsDiscImage(t *testing.T) {
	for name, want := range map[string]bool{
		"tmdb:603.iso": true,
		"Disc.ISO":     true,
		"movie.mkv":    false,
		"iso":          false,
	} {
		if got := IsDiscImage(name); got != want {
			t.Errorf("IsDiscImage(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestSidecarSuffix(t *testing.T) {
	tests := []struct {
		main, name string
		suffix     string
		ok         bool
	}{
		{"movie.mkv", "movie.srt", ".srt", true},
		{"movie.mkv", "movie.en.forced.srt", ".en.forced.srt", true},
		{"Movie.mkv", "movie.EN.srt", ".EN.srt", true},
		{"01 Song.flac", "01 Song.lrc", ".lrc", true},
		{"movie.mkv", "movie2.srt", "", false},
		{"movie.mkv", "movie.nfo", "", false},
		{"movie.mkv", "movie.mkv", "", false},
		{"movie.mkv", "other.srt", "", false},
		{"movie.mkv", "movie", "", false},
	}
	for _, tt := range tests {
		suffix, ok := SidecarSuffix(tt.main, tt.name)
		if suffix != tt.suffix || ok != tt.ok {
			t.Errorf("SidecarSuffix(%q, %q) = %q, %v; want %q, %v", tt.main, tt.name, suffix, ok, tt.suffix, tt.ok)
		}
	}
}

func TestIsSubtitle(t *testing.T) {
	for name, want := range map[string]bool{
		"movie.en.srt": true, "movie.IDX": true, "movie.sub": true, "movie.sup": true,
		"track.lrc": false, "movie.txt": false, "movie.mkv": false,
	} {
		if got := IsSubtitle(name); got != want {
			t.Errorf("IsSubtitle(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestIsCover(t *testing.T) {
	for name, want := range map[string]bool{
		"cover.jpg": true, "Folder.PNG": true, "albumart.webp": true, "jacket.jpeg": true,
		"default.gif": true, "poster.tbn": true, "folder.svg": true,
		"front.jpg": false, "AlbumArtSmall.jpg": false, "cover.txt": false, "cover": false,
		"Cover (1).jpg": false, "cover.jpg.bak": false, "my cover.jpg": false,
		"fanart.jpg": false, "cdart.png": false,
	} {
		if got := IsCover(name); got != want {
			t.Errorf("IsCover(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestIsAlbumImage(t *testing.T) {
	for name, want := range map[string]bool{
		"cover.jpg": true, "Folder.PNG": true,
		"logo.png": true, "clearlogo.png": true, "clearart.png": true, "cdart.png": true, "Disc.PNG": true,
		"banner.jpg": true, "landscape.jpg": true, "thumb.jpg": true,
		"fanart.jpg": true, "background.jpg": true, "art.jpg": true, "backdrop.jpg": true,
		"fanart-1.jpg": true, "background-12.jpg": true, "art-20.webp": true, "Backdrop2.JPG": true,
		"front.jpg": false, "back.jpg": false, "booklet.jpg": false, "discart.png": false, "fanart.txt": false,
		"fanart1.jpg": false, "fanart-0.jpg": false, "fanart-01.jpg": false, "fanart-21.jpg": false,
		"backdrop-1.jpg": false, "art-1-2.jpg": false, "my fanart.jpg": false,
	} {
		if got := IsAlbumImage(name); got != want {
			t.Errorf("IsAlbumImage(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestTextSubtitleFormat(t *testing.T) {
	tests := []struct {
		name, data, want string
	}{
		{"srt", "1\r\n00:00:01,000 --> 00:00:02,000\r\nHello\r\n\r\n2\r\n00:00:03,000 --> 00:00:04,000\r\nWorld\r\n", "SubRip"},
		{"microdvd with BOM", "\xef\xbb\xbf{0}{25}Hello\n{26}{50}World|again\n", "MicroDVD"},
		{"microdvd, open end", "{1}{}Hello\n{30}{}World\n", "MicroDVD"},
		{"mpl2", "[0][25]Hello\n[26][50]World\n", "MPL2"},
		{"tmplayer", "00:00:01:Hello\n00:00:03:World\n", "TMPlayer"},
		{"tmplayer with =", "0:00:01=Hello\n0:00:03=World\n", "TMPlayer"},
		{"subviewer", "[INFORMATION]\n00:00:01.00,00:00:02.00\nHello\n\n00:00:03.00,00:00:04.00\nWorld\n", "SubViewer"},
		{"one time is a note", "Recorded at 20:15:00: a good night.\n", ""},
		{"notes", "Ripped by someone.\nEnjoy!\n", ""},
		{"empty", "", ""},
	}
	dir := t.TempDir()
	for _, tt := range tests {
		path := filepath.Join(dir, tt.name+".txt")
		if err := os.WriteFile(path, []byte(tt.data), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := TextSubtitleFormat(path)
		if err != nil || got != tt.want {
			t.Errorf("%s: TextSubtitleFormat = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
	if _, err := TextSubtitleFormat(filepath.Join(dir, "missing.txt")); err == nil {
		t.Error("no error for a missing file")
	}
}

func TestIsVobSub(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"vobsub.sub":   "\x00\x00\x01\xba\x44\x00\x04\x00",
		"microdvd.sub": "{0}{25}Hello\n",
		"short.sub":    "\x00\x00",
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := IsVobSub(path)
		if want := name == "vobsub.sub"; err != nil || got != want {
			t.Errorf("IsVobSub(%s) = %v, %v; want %v", name, got, err, want)
		}
	}
}

func TestNumberOf(t *testing.T) {
	tests := []struct {
		in       string
		n, total int
	}{
		{"3", 3, 0},
		{"3/12", 3, 12},
		{" 2 / 2 ", 2, 2},
		{"", 0, 0},
		{"A1", 0, 0},
	}
	for _, tt := range tests {
		n, total := numberOf(tt.in)
		if n != tt.n || total != tt.total {
			t.Errorf("numberOf(%q) = %d, %d", tt.in, n, total)
		}
	}
}

// writeWAV writes one second of silent 8 kHz mono PCM.
func writeWAV(t *testing.T, path string) {
	t.Helper()
	const rate, samples = 8000, 8000
	const size = samples * 2
	data := make([]byte, size)
	var b []byte
	b = append(b, "RIFF"...)
	b = binary.LittleEndian.AppendUint32(b, 36+size)
	b = append(b, "WAVEfmt "...)
	b = binary.LittleEndian.AppendUint32(b, 16)
	b = binary.LittleEndian.AppendUint16(b, 1) // PCM
	b = binary.LittleEndian.AppendUint16(b, 1) // mono
	b = binary.LittleEndian.AppendUint32(b, rate)
	b = binary.LittleEndian.AppendUint32(b, rate*2)
	b = binary.LittleEndian.AppendUint16(b, 2)
	b = binary.LittleEndian.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = binary.LittleEndian.AppendUint32(b, size)
	b = append(b, data...)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadTags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "banger lol.wav")
	writeWAV(t, path)
	if err := taglib.WriteTags(path, map[string][]string{
		taglib.Artist:             {"Daft Punk"},
		taglib.AlbumArtist:        {"Daft Punk"},
		taglib.Album:              {"Discovery"},
		taglib.Title:              {"One More Time"},
		taglib.TrackNumber:        {"1/14"},
		taglib.DiscNumber:         {"1/1"},
		taglib.Date:               {"2001-03-12"},
		taglib.MusicBrainzTrackID: {"05cf5b1f-6103-4410-922a-ef41bab995d2"},
	}, 0); err != nil {
		t.Fatalf("WriteTags: %v", err)
	}

	got, err := ReadTags(path)
	if err != nil {
		t.Fatal(err)
	}
	want := Tags{
		Artist: "Daft Punk", AlbumArtist: "Daft Punk", Album: "Discovery", Title: "One More Time",
		Track: 1, Disc: 1, DiscTotal: 1, Year: 2001, MBRecording: "05cf5b1f-6103-4410-922a-ef41bab995d2",
	}
	if got != want {
		t.Fatalf("ReadTags =\n%+v\nwant\n%+v", got, want)
	}
	if !got.Complete() {
		t.Fatal("Complete = false")
	}
}

func TestDuration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.wav")
	writeWAV(t, path)
	if d, err := Duration(path); err != nil || d != time.Second {
		t.Fatalf("Duration = %v, %v", d, err)
	}
}

func TestReadTagsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "untagged.wav")
	writeWAV(t, path)
	got, err := ReadTags(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Complete() {
		t.Fatalf("Complete = true for %+v", got)
	}
}

func TestFingerprint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "fpcalc")
	script := "#!/bin/sh\n[ \"$1\" = -json ] || exit 2\necho '{\"duration\": 201.6, \"fingerprint\": \"AQAAfake\"}'\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}

	fp, d, err := Fingerprint(context.Background(), fake, filepath.Join(dir, "x.mp3"))
	if err != nil || fp != "AQAAfake" || d != 202 {
		t.Fatalf("Fingerprint = %q, %d, %v", fp, d, err)
	}

	failing := filepath.Join(dir, "fpcalc-fail")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'ERROR: bad file' >&2\nexit 1\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	if _, _, err := Fingerprint(context.Background(), failing, "x"); err == nil {
		t.Fatal("expected an error")
	}
}
