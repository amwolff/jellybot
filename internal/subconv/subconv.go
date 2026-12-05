// Package subconv converts subtitles in .txt files to SubRip with ffmpeg:
// Jellyfin does not read .txt subtitles.
package subconv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// demuxers are the ffmpeg demuxers of the formats of media.TextSubtitleFormat
// that Convert converts. ffmpeg reads TMPlayer with its VPlayer demuxer.
// Naming the demuxer avoids a wrong guess, for example LRC for a short
// MPL2 file.
var demuxers = map[string]string{
	"MicroDVD":  "microdvd",
	"MPL2":      "mpl2",
	"SubViewer": "subviewer",
	"TMPlayer":  "vplayer",
}

// Converts reports whether Convert converts subtitles in format (see
// media.TextSubtitleFormat).
func Converts(format string) bool {
	_, ok := demuxers[format]
	return ok
}

// Converter runs ffmpeg and ffprobe.
type Converter struct {
	FFmpeg, FFprobe string
}

// Find returns a Converter for the ffmpeg and ffprobe in PATH, or nil if
// one of them is missing.
func Find() *Converter {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		return nil
	}
	return &Converter{FFmpeg: ffmpeg, FFprobe: ffprobe}
}

// Convert writes the subtitles of the text file at src, which are in
// format, to the existing file dst as SubRip. MicroDVD counts frames:
// unless the first line of src gives the frame rate, Convert uses the
// frame rate of video, the video of the subtitles.
//
// ffmpeg reads the text as UTF-8. Convert fails if a line is not UTF-8,
// rather than leave the line out.
func (c *Converter) Convert(ctx context.Context, src, dst, format, video string) error {
	demuxer, ok := demuxers[format]
	if !ok {
		return fmt.Errorf("subconv: cannot convert %s subtitles", format)
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-f", demuxer}
	if format == "MicroDVD" {
		rate, err := c.frameRate(ctx, video)
		if err != nil {
			return err
		}
		args = append(args, "-subfps", rate)
	}
	args = append(args, "-i", src, "-f", "srt", "-y", dst)

	var stderr bytes.Buffer
	// FFmpeg comes from exec.LookPath or from the tests.
	cmd := exec.CommandContext(ctx, c.FFmpeg, args...) //nolint:gosec // see above
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("subconv: ffmpeg: %w: %s", err, lastLine(stderr.String()))
	}

	b, err := os.ReadFile(dst) //nolint:gosec // the file that ffmpeg wrote
	if err != nil {
		return err
	}
	if !bytes.Contains(b, []byte(" --> ")) {
		return fmt.Errorf("subconv: ffmpeg found no subtitles in %s", src)
	}
	if fixed := endOpenCues(b); !bytes.Equal(fixed, b) {
		return os.WriteFile(dst, fixed, 0o600) //nolint:gosec // the file that ffmpeg wrote
	}
	return nil
}

// ErrNoFrameRate is returned when ffprobe gives no frame rate for a video.
var ErrNoFrameRate = errors.New("subconv: ffprobe gave no frame rate")

// frameRate returns the frame rate of the first video stream of the file
// at path, as a fraction such as "24000/1001".
func (c *Converter) frameRate(ctx context.Context, path string) (string, error) {
	var stdout, stderr bytes.Buffer
	// FFprobe comes from exec.LookPath or from the tests.
	cmd := exec.CommandContext(ctx, c.FFprobe, "-v", "error", "-select_streams", "v:0", //nolint:gosec // see above
		"-show_entries", "stream=avg_frame_rate,r_frame_rate", "-of", "default=noprint_wrappers=1", path)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("subconv: ffprobe: %w: %s", err, lastLine(stderr.String()))
	}
	rate, ok := pickRate(stdout.String())
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNoFrameRate, path)
	}
	return rate, nil
}

// pickRate returns the frame rate of the output of ffprobe: the average
// frame rate, or else the base frame rate.
func pickRate(out string) (string, bool) {
	rates := make(map[string]string)
	for line := range strings.Lines(out) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			rates[k] = v
		}
	}
	for _, key := range []string{"avg_frame_rate", "r_frame_rate"} {
		if validRate(rates[key]) {
			return rates[key], true
		}
	}
	return "", false
}

// validRate reports whether rate is a positive fraction, such as
// "24000/1001". ffprobe gives "0/0" for an unknown rate.
func validRate(rate string) bool {
	n, d, ok := strings.Cut(rate, "/")
	num, err1 := strconv.Atoi(n)
	den, err2 := strconv.Atoi(d)
	return ok && err1 == nil && err2 == nil && num > 0 && den > 0
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}

// openEnd matches the timing line of a cue without an end time, such as
// the last line of a TMPlayer file: ffmpeg ends it 2³² ms (1193 hours)
// after its start.
var openEnd = regexp.MustCompile(`(?m)^(\d{2,}):(\d{2}):(\d{2}),(\d{3}) --> \d{3,}:\d{2}:\d{2},\d{3}`)

// openCueDuration is the duration of a cue without an end time.
const openCueDuration = 5 * time.Second

// endOpenCues ends the cues of the SubRip subtitles b that have no end
// time openCueDuration after their start.
func endOpenCues(b []byte) []byte {
	return openEnd.ReplaceAllFunc(b, func(line []byte) []byte {
		m := openEnd.FindSubmatch(line)
		var parts [4]int
		for i := range parts {
			parts[i], _ = strconv.Atoi(string(m[i+1])) // the digits of the pattern
		}
		start := time.Duration(parts[0])*time.Hour + time.Duration(parts[1])*time.Minute +
			time.Duration(parts[2])*time.Second + time.Duration(parts[3])*time.Millisecond
		return []byte(srtTime(start) + " --> " + srtTime(start+openCueDuration))
	})
}

func srtTime(d time.Duration) string {
	ms := d.Milliseconds()
	return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}
