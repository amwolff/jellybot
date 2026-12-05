// Package engine scans a source directory, identifies its media files, and
// plans where each file goes in the Jellyfin library.
package engine

import (
	"cmp"
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/amwolff/jellybot/internal/ident"
	"github.com/amwolff/jellybot/internal/media"
	"github.com/amwolff/jellybot/internal/subconv"
)

// Options configure a scan.
type Options struct {
	// Source and Dest are absolute, clean paths.
	Source    string
	Dest      string
	Recursive bool
	Jobs      int
	// Subtitles, if set, converts subtitles in .txt files to SubRip in the
	// apply step.
	Subtitles *subconv.Converter
}

// Event is a scan event. Gen is the generation of the scan; a plan ignores
// events from earlier generations.
type Event interface {
	generation() int
}

// Found reports a media file.
type Found struct {
	Gen int
	Row Row
}

// Progress reports the stage of an identification.
type Progress struct {
	Gen   int
	Rel   string
	Stage string
}

// Identified reports the outcome of an identification.
type Identified struct {
	Gen    int
	Rel    string
	Result ident.Result
	Err    error
}

// Others reports the other files of a scan (see Walk). Scan sends it after
// the Found events.
type Others struct {
	Gen int
	// Rels are relative to the source root.
	Rels []string
}

// Done reports the end of a scan. Err is set if the walk failed.
type Done struct {
	Gen int
	Err error
}

func (e Found) generation() int      { return e.Gen }
func (e Progress) generation() int   { return e.Gen }
func (e Identified) generation() int { return e.Gen }
func (e Others) generation() int     { return e.Gen }
func (e Done) generation() int       { return e.Gen }

// Scanner finds and identifies media files.
type Scanner struct {
	Identifier *ident.Identifier
	Log        *slog.Logger
}

// Scan walks opts.Source and emits a Found event for each media file. Then
// it identifies the files with opts.Jobs workers. Done is the last event.
// Scan returns when the scan is complete or ctx is canceled.
func (s *Scanner) Scan(ctx context.Context, gen int, opts Options, emit func(Event)) {
	rows, others, err := Walk(opts)
	if err != nil {
		emit(Done{Gen: gen, Err: err})
		return
	}
	for _, r := range rows {
		emit(Found{Gen: gen, Row: r})
	}
	emit(Others{Gen: gen, Rels: others})

	work := make(chan Row)
	var wg sync.WaitGroup
	for range max(opts.Jobs, 1) {
		wg.Go(func() {
			for r := range work {
				s.identify(ctx, gen, opts, r, emit)
			}
		})
	}
	for _, r := range rows {
		select {
		case work <- r:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(work)
	wg.Wait()

	emit(Done{Gen: gen, Err: ctx.Err()})
}

// Identify identifies one row again, for example after a refresh request.
func (s *Scanner) Identify(ctx context.Context, gen int, opts Options, r Row, emit func(Event)) {
	s.identify(ctx, gen, opts, r, emit)
}

func (s *Scanner) identify(ctx context.Context, gen int, opts Options, r Row, emit func(Event)) {
	if ctx.Err() != nil {
		return
	}
	f := ident.File{
		Path:    filepath.Join(opts.Source, r.Rel),
		Size:    r.Size,
		ModTime: r.ModTime,
		Kind:    r.Kind,
	}
	res, err := s.Identifier.Identify(ctx, f, func(stage string) {
		emit(Progress{Gen: gen, Rel: r.Rel, Stage: stage})
	})
	if ctx.Err() != nil {
		return
	}
	if err != nil && s.Log != nil {
		s.Log.WarnContext(ctx, "identification failed", "path", f.Path, "error", err)
	}
	emit(Identified{Gen: gen, Rel: r.Rel, Result: res, Err: err})
}

// Walk lists the media files of opts.Source, with their sidecars, sorted by
// path. It ignores hidden files and directories, and the destination if it
// is inside the source. Sidecars are next to their main file, or in a
// subtitle directory (see subtitleDirs) next to it. Each audio file also
// gets the images of its album (see albumImages).
//
// A VIDEO_TS folder with a .vob file in it is a DVD: one row of the kind
// media.DVD, with its files as the parts (see dvdRow). The folder that holds
// it must be below the source root. Without opts.Recursive, Walk finds the
// DVDs whose folders are directly in the source root.
//
// Walk also returns the other files in the directories that it lists,
// sorted: the files that are not media files, and not the sidecars, the
// album images, or the warnings of a media file, or the parts of a DVD. The
// apply step leaves them in the source.
func Walk(opts Options) ([]Row, []string, error) {
	dirs := make(map[string]*dirEntries)
	var rows []Row
	get := func(dir string) *dirEntries {
		d := dirs[dir]
		if d == nil {
			d = &dirEntries{}
			dirs[dir] = d
		}
		return d
	}

	if opts.Recursive {
		err := filepath.WalkDir(opts.Source, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				// An unreadable subdirectory must not stop the scan.
				if path != opts.Source && d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return err
			}
			if d.IsDir() {
				if path == opts.Source {
					return nil
				}
				if hidden(d.Name()) || path == opts.Dest {
					return fs.SkipDir
				}
				// The walk still enters it: it can hold videos of
				// its own, and then it is not a subtitle directory.
				if isSubtitleDir(d.Name()) {
					parent := get(filepath.Dir(path))
					parent.subtitleDirs = append(parent.subtitleDirs, d.Name())
				}
				return nil
			}
			dir := get(filepath.Dir(path))
			dir.files = append(dir.files, d)
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	} else {
		entries, err := os.ReadDir(opts.Source)
		if err != nil {
			return nil, nil, err
		}
		root := get(opts.Source)
		for _, e := range entries {
			path := filepath.Join(opts.Source, e.Name())
			switch {
			case !e.IsDir():
				root.files = append(root.files, e)
			case hidden(e.Name()) || path == opts.Dest:
			case isSubtitleDir(e.Name()):
				root.subtitleDirs = append(root.subtitleDirs, e.Name())
			default:
				if dir, files := videoTS(path); dir != "" {
					if r, ok := dvdRow(opts.Source, dir, files); ok {
						rows = append(rows, r)
					}
				}
			}
		}
	}

	for dir, d := range dirs {
		if isVideoTS(filepath.Base(dir)) && dir != opts.Source && filepath.Dir(dir) != opts.Source {
			if r, ok := dvdRow(opts.Source, dir, d.files); ok {
				rows = append(rows, r)
				continue
			}
		}
		var images []AlbumImage
		if slices.ContainsFunc(d.files, isAudio) {
			images = albumImages(opts.Source, dirs, dir)
		}
		for _, r := range dirRows(opts, dir, d) {
			if r.Kind == media.Audio {
				r.AlbumImages = images
			}
			rows = append(rows, r)
		}
	}
	slices.SortFunc(rows, func(a, b Row) int { return cmp.Compare(a.Rel, b.Rel) })
	return rows, otherFiles(opts.Source, dirs, rows), nil
}

// otherFiles returns the files of dirs that are not in rows, sorted.
func otherFiles(root string, dirs map[string]*dirEntries, rows []Row) []string {
	used := make(map[string]bool)
	for _, r := range rows {
		used[r.Rel] = true
		for _, sc := range r.Sidecars {
			used[sc.Rel] = true
		}
		for _, w := range r.Warnings {
			used[w.Rel] = true
		}
		for _, c := range r.AlbumImages {
			used[c.Rel] = true
		}
		for _, part := range r.Parts {
			used[part.Rel] = true
		}
	}
	var out []string
	for dir, d := range dirs {
		for _, e := range d.files {
			if hidden(e.Name()) || !e.Type().IsRegular() {
				continue
			}
			rel, err := filepath.Rel(root, filepath.Join(dir, e.Name()))
			if err == nil && !used[rel] {
				out = append(out, rel)
			}
		}
	}
	slices.Sort(out)
	return out
}

// subtitleDirs are the names, in lower case, of the directories that hold
// subtitles for the videos in their parent directory.
var subtitleDirs = map[string]bool{"sub": true, "subs": true, "subtitle": true, "subtitles": true}

func isSubtitleDir(name string) bool {
	return subtitleDirs[strings.ToLower(name)]
}

func isVideoTS(name string) bool {
	return strings.EqualFold(name, "VIDEO_TS")
}

// videoTS returns the path and the entries of the VIDEO_TS folder in dir, or
// "" if dir has none.
func videoTS(dir string) (string, []fs.DirEntry) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", nil
	}
	for _, e := range entries {
		if e.IsDir() && isVideoTS(e.Name()) {
			path := filepath.Join(dir, e.Name())
			files, err := os.ReadDir(path)
			if err != nil {
				return "", nil
			}
			return path, files
		}
	}
	return "", nil
}

// dvdRow returns the row of the DVD whose VIDEO_TS folder is at dir, with
// the entries of the folder as its parts. ok is false if the folder has no
// .vob file: Jellyfin then does not play it as a DVD.
func dvdRow(root, dir string, entries []fs.DirEntry) (r Row, ok bool) {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return Row{}, false
	}
	r = Row{Rel: rel, Kind: media.DVD, Choice: -1}
	for _, e := range entries {
		if hidden(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		ok = ok || strings.EqualFold(filepath.Ext(e.Name()), ".vob")
		r.Parts = append(r.Parts, Part{Rel: filepath.Join(rel, e.Name()), Size: info.Size()})
		r.Size += info.Size()
		if info.ModTime().After(r.ModTime) {
			r.ModTime = info.ModTime()
		}
	}
	return r, ok
}

// albumImages returns the images of the album of the audio files in dir
// (see media.IsAlbumImage): the images in dir or, if dir is a disc folder
// (see isDiscFolder) without a cover, those in its parent, if the parent
// has images and no audio files of its own. Jellyfin reads the images of a
// multi-disc album in its parent folder.
func albumImages(root string, dirs map[string]*dirEntries, dir string) []AlbumImage {
	images := dirImages(root, dir, dirs[dir])
	if slices.ContainsFunc(images, isCover) || dir == root || !isDiscFolder(filepath.Base(dir)) {
		return images
	}
	parent := filepath.Dir(dir)
	if p := dirs[parent]; p != nil && !slices.ContainsFunc(p.files, isAudio) {
		if pi := dirImages(root, parent, p); len(pi) > 0 {
			return pi
		}
	}
	return images
}

func isCover(i AlbumImage) bool {
	return media.IsCover(filepath.Base(i.Rel))
}

// dirImages returns the album images among the files of dir.
func dirImages(root, dir string, d *dirEntries) []AlbumImage {
	if d == nil {
		return nil
	}
	var out []AlbumImage
	for _, e := range d.files {
		if hidden(e.Name()) || !e.Type().IsRegular() || !media.IsAlbumImage(e.Name()) {
			continue
		}
		info, err := e.Info()
		// Jellyfin ignores empty images.
		if err != nil || info.Size() == 0 {
			continue
		}
		rel, err := filepath.Rel(root, filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, AlbumImage{Rel: rel, Size: info.Size()})
	}
	return out
}

// discPrefixes are the prefixes of the names of the disc folders of an
// album, as Jellyfin knows them (its AlbumStackingPrefixes).
var discPrefixes = []string{"cd", "digital media", "disc", "disk", "vol", "volume", "part", "act"}

var discSeparators = regexp.MustCompile(`[-.()\s]+`)

// isDiscFolder reports whether Jellyfin reads a folder with the name as one
// disc of the album in the parent folder: a prefix such as "CD" or "Disc",
// then a number, as in "CD1", "Disc 2", and "(Disc 3) Bonus" (its
// AlbumParser).
func isDiscFolder(name string) bool {
	name = strings.TrimLeft(discSeparators.ReplaceAllString(name, " "), " ")
	for _, prefix := range discPrefixes {
		if len(name) < len(prefix) || !strings.EqualFold(name[:len(prefix)], prefix) {
			continue
		}
		num, _, _ := strings.Cut(strings.TrimSpace(name[len(prefix):]), " ")
		if _, err := strconv.Atoi(num); err == nil {
			return true
		}
	}
	return false
}

func isAudio(e fs.DirEntry) bool {
	return !e.IsDir() && !hidden(e.Name()) && media.Classify(e.Name()) == media.Audio
}

// dirEntries are the files of one directory and the names of its subtitle
// directories.
type dirEntries struct {
	files        []fs.DirEntry
	subtitleDirs []string
}

// dirRows returns the rows of the media files in dir, with their sidecars
// and warnings.
func dirRows(opts Options, dir string, d *dirEntries) []Row {
	rel := func(path string) string {
		r, err := filepath.Rel(opts.Source, path)
		if err != nil {
			return path
		}
		return r
	}

	var mains []*Row
	var names []string // the file name of each main file
	var videos []int   // the indexes of the videos in mains
	var others []fs.DirEntry
	for _, e := range d.files {
		if hidden(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		kind := media.Classify(e.Name())
		if kind != media.Video && kind != media.Audio {
			others = append(others, e)
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if kind == media.Video {
			videos = append(videos, len(mains))
		}
		mains = append(mains, &Row{
			Rel:     rel(filepath.Join(dir, e.Name())),
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Kind:    kind,
			Choice:  -1,
		})
		names = append(names, e.Name())
	}
	if len(mains) == 0 {
		return nil
	}

	// match returns the index of the main file whose base name name matches
	// for the most characters, and the suffix, or -1.
	match := func(name string, onlyVideos bool) (int, string) {
		best, bestSuffix := -1, ""
		for i, main := range names {
			if onlyVideos && mains[i].Kind != media.Video {
				continue
			}
			suffix, ok := media.MatchSuffix(main, name)
			if ok && (best < 0 || len(suffix) < len(bestSuffix)) {
				best, bestSuffix = i, suffix
			}
		}
		return best, bestSuffix
	}

	// add gives the file at path to mains[i] as a sidecar with suffix. A
	// .txt file must hold subtitles, which become .srt subtitles, or a
	// warning if jellybot cannot convert them.
	add := func(i int, path, suffix string, e fs.DirEntry) {
		r := mains[i]
		var format string
		if isText(e.Name()) {
			var err error
			format, err = media.TextSubtitleFormat(path)
			if err != nil || format == "" {
				return
			}
			if text := textSubtitleProblem(path, format, opts.Subtitles != nil); text != "" {
				r.Warnings = append(r.Warnings, Warning{Rel: rel(path), Text: text})
				return
			}
			suffix = strings.TrimSuffix(suffix, filepath.Ext(suffix)) + ".srt"
		}
		info, err := e.Info()
		if err != nil {
			return
		}
		r.Sidecars = append(r.Sidecars, Sidecar{Rel: rel(path), Suffix: suffix, Size: info.Size(), Format: format})
	}

	// A sidecar goes with the main file whose base name it matches for the
	// most characters. Subtitles in a .txt file can only go with a video:
	// for audio, Jellyfin reads .txt files as lyrics.
	for _, e := range others {
		switch name := e.Name(); {
		case media.Classify(name) == media.Sidecar:
			if i, suffix := match(name, false); i >= 0 {
				add(i, filepath.Join(dir, name), suffix, e)
			}
		case isText(name):
			if i, suffix := match(name, true); i >= 0 {
				add(i, filepath.Join(dir, name), suffix, e)
			}
		}
	}

	// A subtitle file in a subtitle directory goes with the video whose base
	// name it matches. If it matches none and there is one video, it goes
	// with that video.
	for _, sub := range d.subtitleDirs {
		if len(videos) == 0 {
			break
		}
		subDir := filepath.Join(dir, sub)
		entries, err := os.ReadDir(subDir)
		if err != nil || slices.ContainsFunc(entries, isMedia) {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if hidden(name) || !e.Type().IsRegular() || !media.IsSubtitle(name) && !isText(name) {
				continue
			}
			i, suffix := match(name, true)
			if i < 0 && len(videos) == 1 {
				i, suffix = videos[0], looseSuffix(name)
			}
			if i >= 0 {
				add(i, filepath.Join(subDir, name), suffix, e)
			}
		}
	}

	rows := make([]Row, 0, len(mains))
	for _, r := range mains {
		checkVobSub(opts.Source, r)
		checkTextNames(r)
		slices.SortFunc(r.Sidecars, func(a, b Sidecar) int { return cmp.Compare(a.Rel, b.Rel) })
		slices.SortFunc(r.Warnings, func(a, b Warning) int { return cmp.Compare(a.Rel, b.Rel) })
		rows = append(rows, *r)
	}
	return rows
}

func isMedia(e fs.DirEntry) bool {
	k := media.Classify(e.Name())
	return !e.IsDir() && (k == media.Video || k == media.Audio)
}

func isText(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".txt")
}

// textSubtitleProblem returns why the .txt file at path, which holds
// subtitles in format, cannot become .srt subtitles, or "". SubRip needs
// only the new extension; the other formats need ffmpeg (see subconv) and
// UTF-8 text.
func textSubtitleProblem(path, format string, canConvert bool) string {
	const why = " (Jellyfin does not read .txt subtitles)"
	switch {
	case format == "SubRip":
		return ""
	case !subconv.Converts(format):
		return format + " subtitles in a .txt file: convert it to .srt" + why
	case !canConvert:
		return format + " subtitles in a .txt file: install ffmpeg to convert it" + why
	}
	if ok, err := media.IsUTF8(path); err != nil || !ok {
		return format + " subtitles in a non-UTF-8 .txt file: convert it to .srt" + why
	}
	return ""
}

// checkTextNames moves the subtitles of r from .txt files that would get
// the name of other subtitles to its warnings: for example Movie.txt, if
// Movie.srt is there too.
func checkTextNames(r *Row) {
	others := make(map[string]string) // lower-case suffix → source
	for _, sc := range r.Sidecars {
		if !isText(sc.Rel) {
			others[strings.ToLower(sc.Suffix)] = sc.Rel
		}
	}
	kept := r.Sidecars[:0]
	for _, sc := range r.Sidecars {
		if other, ok := others[strings.ToLower(sc.Suffix)]; ok && isText(sc.Rel) {
			r.Warnings = append(r.Warnings, Warning{Rel: sc.Rel, Text: sc.Format + " subtitles in a .txt file; jellybot leaves it, because it would get the name of " + filepath.Base(other)})
			continue
		}
		kept = append(kept, sc)
	}
	r.Sidecars = kept
}

// numberedName matches the names of the subtitle files in the Subs
// directories of RARBG releases, for example "2_English".
var numberedName = regexp.MustCompile(`^(\d+)_(.+)$`)

// looseSuffix returns the sidecar suffix of a subtitle file whose name does
// not start with the base name of its video: the whole name, for example
// ".English.srt" for "English.srt". Jellyfin finds the language in the
// parts between the dots, so "2_English.srt" gets ".2.English.srt".
func looseSuffix(name string) string {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if m := numberedName.FindStringSubmatch(stem); m != nil {
		stem = m[1] + "." + m[2]
	}
	return "." + stem + ext
}

// checkVobSub moves the incomplete VobSub subtitles of r to its warnings.
// Jellyfin reads the .idx file, and the .idx file needs the .sub file with
// the same name. A .sub file without a .idx file is fine if it is MicroDVD
// text.
func checkVobSub(source string, r *Row) {
	// The sidecars that have the same suffix apart from the extension
	// get the same name.
	has := make(map[string]bool)
	key := func(suffix, ext string) string {
		return strings.TrimSuffix(suffix, filepath.Ext(suffix)) + ext
	}
	for _, sc := range r.Sidecars {
		has[key(sc.Suffix, strings.ToLower(filepath.Ext(sc.Suffix)))] = true
	}

	kept := r.Sidecars[:0]
	for _, sc := range r.Sidecars {
		switch strings.ToLower(filepath.Ext(sc.Suffix)) {
		case ".idx":
			if !has[key(sc.Suffix, ".sub")] {
				r.Warnings = append(r.Warnings, Warning{Rel: sc.Rel, Text: "VobSub index without its .sub file; jellybot moves the two only together"})
				continue
			}
		case ".sub":
			if !has[key(sc.Suffix, ".idx")] {
				if vob, err := media.IsVobSub(filepath.Join(source, sc.Rel)); err == nil && vob {
					r.Warnings = append(r.Warnings, Warning{Rel: sc.Rel, Text: "VobSub data without its .idx file; jellybot moves the two only together"})
					continue
				}
			}
		}
		kept = append(kept, sc)
	}
	r.Sidecars = kept
}

func hidden(name string) bool {
	return strings.HasPrefix(name, ".")
}
