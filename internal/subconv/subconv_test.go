package subconv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEndOpenCues(t *testing.T) {
	in := "1\n00:00:01,000 --> 00:00:03,000\nHello\n\n" +
		"2\n00:59:58,500 --> 1193:03:12,279\nWorld\n"
	want := "1\n00:00:01,000 --> 00:00:03,000\nHello\n\n" +
		"2\n00:59:58,500 --> 01:00:03,500\nWorld\n"
	if got := string(endOpenCues([]byte(in))); got != want {
		t.Fatalf("endOpenCues =\n%s\nwant\n%s", got, want)
	}
}

func TestValidRate(t *testing.T) {
	for rate, want := range map[string]bool{
		"24000/1001": true,
		"25/1":       true,
		"0/0":        false,
		"25":         false,
		"":           false,
		"x/1":        false,
		"25/0":       false,
	} {
		if got := validRate(rate); got != want {
			t.Errorf("validRate(%q) = %v, want %v", rate, got, want)
		}
	}
}

func TestPickRate(t *testing.T) {
	for out, want := range map[string]string{
		"r_frame_rate=60000/1001\navg_frame_rate=30000/1001\n": "30000/1001",
		"r_frame_rate=25/1\navg_frame_rate=0/0\n":              "25/1",
		"r_frame_rate=0/0\navg_frame_rate=0/0\n":               "",
		"":                                                     "",
	} {
		if got, ok := pickRate(out); got != want || ok != (want != "") {
			t.Errorf("pickRate(%q) = %q, %v; want %q", out, got, ok, want)
		}
	}
}

// converter returns the Converter of PATH, or skips the test.
func converter(t *testing.T) *Converter {
	t.Helper()
	c := Find()
	if c == nil {
		t.Skip("ffmpeg or ffprobe is not in PATH")
	}
	return c
}

// ffmpeg runs ffmpeg with args to make a test file.
func ffmpeg(t *testing.T, c *Converter, args ...string) {
	t.Helper()
	args = append([]string{"-nostdin", "-hide_banner", "-loglevel", "error"}, args...)
	if out, err := exec.Command(c.FFmpeg, args...).CombinedOutput(); err != nil { //nolint:gosec // the test's own ffmpeg
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
}

func TestConvert(t *testing.T) {
	c := converter(t)
	dir := t.TempDir()
	video := filepath.Join(dir, "video.mkv")
	ffmpeg(t, c, "-f", "lavfi", "-i", "color=c=black:s=16x16:r=25:d=1", "-c:v", "ffv1", video)

	for _, tc := range []struct {
		name, format, in, want string
	}{
		{
			// The frame rate of the video: 25 frames are a second.
			name: "microdvd", format: "MicroDVD",
			in:   "{25}{50}Hello\n{75}{100}World|again\n",
			want: "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n2\n00:00:03,000 --> 00:00:04,000\nWorld\r\nagain\n\n", // ffmpeg ends the lines of a cue with CRLF
		},
		{
			// The frame rate of the first line wins.
			name: "microdvd with frame rate", format: "MicroDVD",
			in:   "{1}{1}23.976\n{24}{48}Hello\n{72}{96}World\n",
			want: "1\n00:00:01,001 --> 00:00:02,002\nHello\n\n2\n00:00:03,003 --> 00:00:04,004\nWorld\n\n",
		},
		{
			name: "microdvd with BOM", format: "MicroDVD",
			in:   "\xef\xbb\xbf{25}{50}Hello\n{75}{100}World\n",
			want: "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n2\n00:00:03,000 --> 00:00:04,000\nWorld\n\n",
		},
		{
			// A short MPL2 file, which ffmpeg guesses to be LRC.
			name: "mpl2", format: "MPL2",
			in:   "[10][20]Hello\n[30][40]/World\n",
			want: "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n2\n00:00:03,000 --> 00:00:04,000\n<i>World</i>\n\n",
		},
		{
			name: "tmplayer", format: "TMPlayer",
			in:   "00:00:01:Hello\n0:00:03=Zażółć gęślą\n",
			want: "1\n00:00:01,000 --> 00:00:03,000\nHello\n\n2\n00:00:03,000 --> 00:00:08,000\nZażółć gęślą\n\n",
		},
		{
			name: "subviewer", format: "SubViewer",
			in:   "[INFORMATION]\n[END INFORMATION]\n00:00:01.00,00:00:02.00\nHello\n\n00:00:03.00,00:00:04.00\nWorld\n",
			want: "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n2\n00:00:03,000 --> 00:00:04,000\nWorld\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "sub.txt")
			if err := os.WriteFile(src, []byte(tc.in), 0o600); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(t.TempDir(), "sub")
			if err := os.WriteFile(dst, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := c.Convert(context.Background(), src, dst, tc.format, video); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(dst) //nolint:gosec // the test's own file
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("Convert wrote\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestConvertFailure(t *testing.T) {
	c := converter(t)
	dir := t.TempDir()
	video := filepath.Join(dir, "video.mkv")
	ffmpeg(t, c, "-f", "lavfi", "-i", "color=c=black:s=16x16:r=25:d=1", "-c:v", "ffv1", video)
	audio := filepath.Join(dir, "audio.wav")
	ffmpeg(t, c, "-f", "lavfi", "-i", "sine=d=1", audio)

	for _, tc := range []struct {
		name, format, in, video, want string
	}{
		// ffmpeg would leave out the line in Windows-1250.
		{"not UTF-8", "MicroDVD", "{25}{50}Hello\n{75}{100}Za\xbf\xf3\xb3\xe6\n", video, "ffmpeg"},
		{"no subtitles", "MPL2", "Hello\n", video, "no subtitles"},
		{"no frame rate", "MicroDVD", "{25}{50}Hello\n{75}{100}World\n", audio, "no frame rate"},
		{"other format", "SubRip", "1\n00:00:01,000 --> 00:00:02,000\nHello\n", video, "cannot convert SubRip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "sub.txt")
			if err := os.WriteFile(src, []byte(tc.in), 0o600); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(t.TempDir(), "sub")
			if err := os.WriteFile(dst, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			err := c.Convert(context.Background(), src, dst, tc.format, tc.video)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Convert = %v, want an error with %q", err, tc.want)
			}
			if tc.name == "no frame rate" && !errors.Is(err, ErrNoFrameRate) {
				t.Fatalf("Convert = %v, want ErrNoFrameRate", err)
			}
		})
	}
}
