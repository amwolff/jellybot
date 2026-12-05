package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/amwolff/jellybot/internal/ident"
	"github.com/amwolff/jellybot/internal/jellyfin"
	"github.com/amwolff/jellybot/internal/media"
	"github.com/amwolff/jellybot/internal/oshash"
	"github.com/amwolff/jellybot/internal/subconv"
)

// State is the identification state of a row.
type State int

// Identification states.
const (
	StatePending State = iota
	StateWorking
	StateIdentified
	StateAmbiguous
	StateUnmatched
	StateFailed
)

// Status is the state of a row with respect to its destination.
type Status int

// Destination states.
const (
	// StatusNone means that the row has no destination.
	StatusNone Status = iota
	// StatusReady means that the apply step can copy or move the row.
	StatusReady
	// StatusInPlace means that the destination is the source.
	StatusInPlace
	// StatusPresent means that the destination holds the same contents.
	StatusPresent
	// StatusConflict means that the apply step must not touch the row.
	StatusConflict
	// StatusNoName means that the identity gives no valid destination name,
	// for example because the name is too long.
	StatusNoName
)

// Sidecar is a sidecar file of a row.
type Sidecar struct {
	// Rel is relative to the source root.
	Rel    string
	Suffix string
	Size   int64
	// Format is the format of the subtitles in a .txt file (see
	// media.TextSubtitleFormat). The apply step converts them to SubRip,
	// unless they are SubRip.
	Format string
}

// AlbumImage is an image of an album, such as its cover (see
// media.IsAlbumImage).
type AlbumImage struct {
	// Rel is relative to the source root.
	Rel  string
	Size int64
	// Dest is relative to the destination root. It is empty if the image
	// stays in the source, and then Note tells why.
	Dest string
	Note string
}

// Part is a file of a DVD row (see media.DVD).
type Part struct {
	// Rel is relative to the source root.
	Rel  string
	Size int64
}

// Warning is about a file that seems to belong with a row, but that the
// apply step leaves in the source, for example subtitles in a .txt file.
type Warning struct {
	// Rel is relative to the source root.
	Rel  string
	Text string
}

// Row is one media file and its plan, or one DVD: its VIDEO_TS folder.
type Row struct {
	// Rel is relative to the source root. Size is the size of the file, or
	// the size of all the parts of a DVD.
	Rel      string
	Size     int64
	ModTime  time.Time
	Kind     media.Kind
	Sidecars []Sidecar
	Warnings []Warning
	// Parts are the files of a DVD, in its VIDEO_TS folder.
	Parts []Part
	// AlbumImages are the images of the album of an audio file. Walk gives
	// the same images to each audio file of an album (see albumImages).
	AlbumImages []AlbumImage

	State  State
	Stage  string
	Result ident.Result
	Err    error

	// Choices of the user.
	Skip         bool
	Unidentified bool
	// Choice indexes Result.Candidates; -1 means no choice.
	Choice int

	// Dest is relative to the destination root, or empty.
	Dest   string
	Status Status
	// Note explains StatusConflict and StatusNoName.
	Note string
	// Images are the album images that go with the row: Recompute gives
	// the images of an album to one row of the album that the apply step
	// includes.
	Images []AlbumImage

	// Outcome of the apply step.
	Applied  bool
	ApplyErr error

	// The last disk check, for the destination diskDest.
	diskDest   string
	diskStatus Status
	diskNote   string
}

// Identity returns the identity that the row uses, or nil.
func (r *Row) Identity() *ident.Identity {
	switch r.State {
	case StateIdentified:
		return r.Result.Identity
	case StateAmbiguous:
		if r.Choice >= 0 && r.Choice < len(r.Result.Candidates) {
			return &r.Result.Candidates[r.Choice]
		}
	}
	return nil
}

// Included reports whether the apply step includes the row.
func (r *Row) Included() bool {
	return !r.Skip && !r.Applied && r.Status == StatusReady
}

// Busy reports whether the identification of the row is not complete.
func (r *Row) Busy() bool {
	return r.State == StatePending || r.State == StateWorking
}

// Text describes the destination side of the row for display.
func (r *Row) Text() string {
	switch {
	case r.Applied && r.ApplyErr != nil:
		return "✓ " + r.Dest + " (⚠ " + r.ApplyErr.Error() + ")"
	case r.Applied:
		return "✓ " + r.Dest
	case r.ApplyErr != nil:
		return "✗ " + r.ApplyErr.Error()
	case r.State == StatePending:
		return "waiting"
	case r.State == StateWorking:
		return r.Stage + "…"
	case r.State == StateFailed:
		return "✗ error: " + r.Err.Error()
	case r.State == StateAmbiguous && r.Identity() == nil:
		return fmt.Sprintf("⚠ ambiguous (%d candidates)", len(r.Result.Candidates))
	case r.State == StateUnmatched && !r.Unidentified:
		return "✗ unmatched: " + r.Result.Reason
	}

	switch r.Status {
	case StatusInPlace:
		return "= in place: " + r.Dest
	case StatusPresent:
		return "= already in library: " + r.Dest
	case StatusConflict:
		return "⚠ conflict: " + r.Note
	case StatusNoName:
		return "✗ cannot rename: " + r.Note
	}
	if r.Unidentified {
		return "→ " + r.Dest
	}
	return r.Dest
}

// Counts summarizes a plan.
type Counts struct {
	Total, Busy, Matched, Ambiguous, Unmatched, Failed int
	Ready, Conflicts                                   int
	ReadyBytes                                         int64
	// Warnings counts the warnings of the rows that are not skipped, and
	// ReadyWarnings those of the rows that the apply step includes.
	Warnings, ReadyWarnings int
	// Others counts the other files of the scan (see Walk).
	Others int
}

// Plan holds the rows of a scan and computes their destinations.
type Plan struct {
	Opts   Options
	Layout jellyfin.Layout
	Gen    int
	Rows   []*Row
	// Others are the other files of the scan (see Walk), relative to the
	// source root. The apply step leaves them in the source.
	Others []string
	Done   bool
	Err    error

	index map[string]*Row
	// imageDisk holds the last disk check of each album image, by source
	// path.
	imageDisk map[string]diskCheck
	// dirty means that an event changed the plan after the last
	// Recompute.
	dirty bool
}

// NewPlan returns an empty plan for a scan of generation gen.
func NewPlan(opts Options, layout jellyfin.Layout, gen int) *Plan {
	return &Plan{Opts: opts, Layout: layout, Gen: gen, index: make(map[string]*Row), imageDisk: make(map[string]diskCheck)}
}

// Row returns the row at rel, or nil.
func (p *Plan) Row(rel string) *Row {
	p.Sync()
	return p.index[rel]
}

// Sync computes the destinations again if events changed the plan. Handle
// does not do this itself, because a large scan sends many events and each
// computation examines every row; Sync lets the owner do it once for many
// events (for example, once for each rendered frame).
func (p *Plan) Sync() {
	if p.dirty {
		p.Recompute()
	}
}

// Handle applies a scan event and reports whether it changed the plan.
// It ignores events of other generations.
func (p *Plan) Handle(e Event) bool {
	if e.generation() != p.Gen {
		return false
	}

	switch e := e.(type) {
	case Found:
		r := e.Row
		if old := p.index[r.Rel]; old != nil {
			return false
		}
		p.Rows = append(p.Rows, &r)
		p.index[r.Rel] = &r
		return true

	case Progress:
		r := p.index[e.Rel]
		if r == nil {
			return false
		}
		r.State, r.Stage = StateWorking, e.Stage
		return true

	case Identified:
		r := p.index[e.Rel]
		if r == nil {
			return false
		}
		r.Result, r.Err, r.Stage = e.Result, e.Err, ""
		switch {
		case e.Err != nil:
			r.State = StateFailed
		case e.Result.Identity != nil:
			r.State = StateIdentified
		case len(e.Result.Candidates) > 0:
			r.State = StateAmbiguous
			r.Choice = -1
		default:
			r.State = StateUnmatched
		}
		p.dirty = true
		return true

	case Others:
		p.Others = e.Rels
		return true

	case Done:
		p.Done, p.Err = true, e.Err
		return true
	}
	return false
}

// Counts summarizes the plan.
func (p *Plan) Counts() Counts {
	p.Sync()
	var c Counts
	c.Total = len(p.Rows)
	c.Others = len(p.Others)
	for _, r := range p.Rows {
		switch r.State {
		case StatePending, StateWorking:
			c.Busy++
		case StateIdentified:
			c.Matched++
		case StateAmbiguous:
			c.Ambiguous++
		case StateUnmatched:
			c.Unmatched++
		case StateFailed:
			c.Failed++
		}
		if r.Included() {
			c.Ready++
			c.ReadyBytes += r.Size
			for _, sc := range r.Sidecars {
				c.ReadyBytes += sc.Size
			}
			for _, cv := range r.Images {
				if cv.Dest != "" {
					c.ReadyBytes += cv.Size
				}
			}
			c.ReadyWarnings += r.warnings()
		}
		if !r.Skip {
			c.Warnings += r.warnings()
		}
		if !r.Skip && r.Status == StatusConflict {
			c.Conflicts++
		}
	}
	return c
}

// warnings returns the number of the warnings of r, with the album images
// that stay in the source.
func (r *Row) warnings() int {
	n := len(r.Warnings)
	for _, c := range r.Images {
		if c.Note != "" {
			n++
		}
	}
	return n
}

// Recompute computes the destination and the status of each row.
func (p *Plan) Recompute() {
	p.dirty = false
	for _, r := range p.Rows {
		if r.Applied {
			continue
		}
		r.Dest, r.Status, r.Note = "", StatusNone, ""
		var dest string
		var err error
		switch id := r.Identity(); {
		case id != nil && r.Kind == media.DVD:
			dest, err = p.Layout.DVDPath(*id, filepath.Base(r.Rel))
		case id != nil:
			var suffixes []string
			for _, sc := range r.Sidecars {
				suffixes = append(suffixes, sc.Suffix)
			}
			dest, err = p.Layout.Path(*id, filepath.Ext(r.Rel), suffixes...)
		case r.State == StateUnmatched && r.Unidentified && r.Kind == media.DVD:
			dest = p.Layout.UnidentifiedDVDPath(r.Rel)
		case r.State == StateUnmatched && r.Unidentified:
			dest = p.Layout.UnidentifiedPath(r.Rel)
		default:
			continue
		}
		if err != nil {
			r.Status, r.Note = StatusNoName, err.Error()
			continue
		}
		r.Dest, r.Status = dest, StatusReady
	}

	// Two rows (or sidecars) must not have the same destination.
	owners := make(map[string]*Row)
	for _, r := range p.Rows {
		if r.Skip || r.Applied || r.Status != StatusReady {
			continue
		}
		for _, d := range r.destinations() {
			switch other := owners[d]; {
			case other == r:
				// For example, Movie.en.srt and Subs/Movie.en.srt.
				r.Status, r.Note = StatusConflict, "two sidecars go to "+filepath.Base(d)
			case other != nil:
				other.Status, other.Note = StatusConflict, "same destination as "+r.Rel
				r.Status, r.Note = StatusConflict, "same destination as "+other.Rel
			}
			owners[d] = r
		}
	}
	p.checkDVDFolders()

	for _, r := range p.Rows {
		if r.Applied || r.Status != StatusReady {
			continue
		}
		p.checkDisk(r)
	}

	p.placeAlbumImages()
}

// checkDVDFolders makes sure that no other row goes to the folder of a DVD:
// Jellyfin plays a folder with a VIDEO_TS folder in it as the DVD, and does
// not see the other videos in it.
func (p *Plan) checkDVDFolders() {
	dvds := make(map[string]*Row) // the folder of a VIDEO_TS folder → its row
	for _, r := range p.Rows {
		if r.Kind == media.DVD && !r.Skip && !r.Applied && r.Status == StatusReady {
			dvds[filepath.Dir(r.Dest)] = r
		}
	}
	for _, r := range p.Rows {
		if r.Kind == media.DVD || r.Skip || r.Applied || r.Status != StatusReady {
			continue
		}
		if d := dvds[filepath.Dir(r.Dest)]; d != nil {
			d.Status, d.Note = StatusConflict, "same folder as "+r.Rel
			r.Status, r.Note = StatusConflict, "same folder as the DVD "+d.Rel
		}
	}
}

// placeAlbumImages gives the images of each album to the first row of the
// album that the apply step includes. The images go to the directory of the
// tracks, if all the tracks of the album that have a destination go to one
// directory.
func (p *Plan) placeAlbumImages() {
	type album struct {
		images []AlbumImage
		rows   []*Row
	}
	var keys []string
	albums := make(map[string]*album)
	// An image that went with an applied row is done.
	done := make(map[string]bool)
	for _, r := range p.Rows {
		if r.Applied {
			for _, c := range r.Images {
				if c.Dest != "" {
					done[c.Rel] = true
				}
			}
			continue
		}
		r.Images = nil
		if len(r.AlbumImages) == 0 {
			continue
		}
		// The images of an album are in one directory.
		key := filepath.Dir(r.AlbumImages[0].Rel)
		a := albums[key]
		if a == nil {
			a = &album{images: r.AlbumImages}
			albums[key] = a
			keys = append(keys, key)
		}
		a.rows = append(a.rows, r)
	}

	owners := make(map[string]string) // image destination → image source
	for _, key := range keys {
		a := albums[key]
		var carrier *Row
		dirs := make(map[string]bool)
		for _, r := range a.rows {
			if r.Skip || r.Identity() == nil || r.Dest == "" {
				continue
			}
			dirs[filepath.Dir(r.Dest)] = true
			if carrier == nil && r.Included() {
				carrier = r
			}
		}
		if carrier == nil {
			continue
		}
		for _, c := range a.images {
			if done[c.Rel] {
				continue
			}
			dest := filepath.Join(filepath.Dir(carrier.Dest), filepath.Base(c.Rel))
			switch other, taken := owners[dest]; {
			case len(dirs) > 1:
				c.Note = fmt.Sprintf("its tracks go to %d albums", len(dirs))
			case taken:
				c.Note = "same destination as " + other
			default:
				owners[dest] = c.Rel
				switch status, note := p.checkAlbumImage(c, dest); status {
				case StatusReady:
					c.Dest = dest
				case StatusConflict:
					c.Note = note
				default:
					// In place, or already in the library.
					continue
				}
			}
			carrier.Images = append(carrier.Images, c)
		}
	}
}

// destinations returns the destinations of the row and its sidecars,
// relative to the destination root.
func (r *Row) destinations() []string {
	out := []string{r.Dest}
	for _, sc := range r.Sidecars {
		out = append(out, jellyfin.SidecarPath(r.Dest, sc.Suffix))
	}
	return out
}

// InvalidateDisk makes the next Recompute examine the disk again, for
// example after the apply step.
func (p *Plan) InvalidateDisk() {
	for _, r := range p.Rows {
		r.diskDest = ""
	}
	clear(p.imageDisk)
}

// diskCheck is the last disk check of an album image, for the destination
// dest.
type diskCheck struct {
	dest   string
	status Status
	note   string
}

// checkAlbumImage compares the destination dest of the album image c with
// the files on disk. It examines the disk only when the destination changed.
func (p *Plan) checkAlbumImage(c AlbumImage, dest string) (Status, string) {
	if d, ok := p.imageDisk[c.Rel]; ok && d.dest == dest {
		return d.status, d.note
	}
	status, note := p.examine(c.Rel, c.Size, dest)
	p.imageDisk[c.Rel] = diskCheck{dest: dest, status: status, note: note}
	return status, note
}

// checkDisk compares the destination of r with the files on disk. It
// examines the disk only when the destination changed.
func (p *Plan) checkDisk(r *Row) {
	if r.diskDest != r.Dest {
		p.examineDisk(r)
		r.diskDest, r.diskStatus, r.diskNote = r.Dest, r.Status, r.Note
		return
	}
	r.Status, r.Note = r.diskStatus, r.diskNote
}

func (p *Plan) examineDisk(r *Row) {
	if r.Kind == media.DVD {
		r.Status, r.Note = p.examineDVD(r)
		return
	}
	r.Status, r.Note = p.examine(r.Rel, r.Size, r.Dest)
	if r.Status != StatusReady {
		return
	}
	for _, sc := range r.Sidecars {
		d := jellyfin.SidecarPath(r.Dest, sc.Suffix)
		if _, err := os.Lstat(filepath.Join(p.Opts.Dest, d)); !errors.Is(err, fs.ErrNotExist) {
			r.Status, r.Note = StatusConflict, "a file is at "+d
			return
		}
	}
}

// examineDVD compares the parts of the DVD r with the files in its
// destination folder. It returns StatusReady if the folder does not exist.
func (p *Plan) examineDVD(r *Row) (Status, string) {
	src := filepath.Join(p.Opts.Source, r.Rel)
	dst := filepath.Join(p.Opts.Dest, r.Dest)
	if src == dst {
		return StatusInPlace, ""
	}
	_, err := os.Lstat(dst)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return StatusReady, ""
	case err != nil:
		return StatusConflict, err.Error()
	}
	for _, part := range r.Parts {
		if status, _ := p.examine(part.Rel, part.Size, filepath.Join(r.Dest, filepath.Base(part.Rel))); status != StatusPresent {
			return StatusConflict, "a different folder is at " + r.Dest
		}
	}
	return StatusPresent, ""
}

// examine compares the source file at rel (of size bytes) with its
// destination dest. It returns StatusReady if dest does not exist.
func (p *Plan) examine(rel string, size int64, dest string) (Status, string) {
	src := filepath.Join(p.Opts.Source, rel)
	dst := filepath.Join(p.Opts.Dest, dest)
	if src == dst {
		return StatusInPlace, ""
	}
	fi, err := os.Lstat(dst)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return StatusReady, ""
	case err != nil:
		return StatusConflict, err.Error()
	}
	same, err := sameContents(src, dst, size, fi)
	switch {
	case err != nil:
		return StatusConflict, err.Error()
	case same:
		return StatusPresent, ""
	}
	return StatusConflict, "a different file is at " + dest
}

// sameContents compares the file at src (of size bytes) with the file at
// dst by size and OpenSubtitles hash, or byte by byte for small files.
func sameContents(src, dst string, size int64, dstInfo fs.FileInfo) (bool, error) {
	if !dstInfo.Mode().IsRegular() || dstInfo.Size() != size {
		return false, nil
	}
	if size < oshash.MinSize {
		a, err := os.ReadFile(src) //nolint:gosec // comparing planned files is the purpose
		if err != nil {
			return false, err
		}
		b, err := os.ReadFile(dst) //nolint:gosec // comparing planned files is the purpose
		if err != nil {
			return false, err
		}
		return bytes.Equal(a, b), nil
	}
	ha, _, err := oshash.File(src)
	if err != nil {
		return false, err
	}
	hb, _, err := oshash.File(dst)
	if err != nil {
		return false, err
	}
	return ha == hb, nil
}

// Op is one file operation of the apply step.
type Op struct {
	Row *Row
	// Rel is the source path of Row, relative to the source root.
	Rel string
	// Src and Dst are absolute.
	Src, Dst string
	Size     int64
	// Sidecar is true for a sidecar or an album image of Row.
	Sidecar bool
	// Files, if set, are the names of the files in the directory Src that
	// the operation copies or moves into the new directory Dst, as one
	// unit: the parts of a DVD (see fsop.ApplyDir).
	Files []string
	// Convert, if set, writes the file Src in another format to the
	// temporary file dst (see fsop.Applier.Convert).
	Convert func(ctx context.Context, src, dst string) error
}

// Ops returns the operations for the included rows: each main file, then
// its sidecars and its album images.
func (p *Plan) Ops() []Op {
	p.Sync()
	var ops []Op
	for _, r := range p.Rows {
		if !r.Included() {
			continue
		}
		var files []string
		for _, part := range r.Parts {
			files = append(files, filepath.Base(part.Rel))
		}
		video := filepath.Join(p.Opts.Dest, r.Dest)
		ops = append(ops, Op{
			Row:   r,
			Rel:   r.Rel,
			Src:   filepath.Join(p.Opts.Source, r.Rel),
			Dst:   video,
			Size:  r.Size,
			Files: files,
		})
		for _, sc := range r.Sidecars {
			op := Op{
				Row:     r,
				Rel:     r.Rel,
				Src:     filepath.Join(p.Opts.Source, sc.Rel),
				Dst:     filepath.Join(p.Opts.Dest, jellyfin.SidecarPath(r.Dest, sc.Suffix)),
				Size:    sc.Size,
				Sidecar: true,
			}
			if conv := p.Opts.Subtitles; conv != nil && subconv.Converts(sc.Format) {
				// The video is in place when its sidecars go.
				format := sc.Format
				op.Convert = func(ctx context.Context, src, dst string) error {
					return conv.Convert(ctx, src, dst, format, video)
				}
			}
			ops = append(ops, op)
		}
		for _, c := range r.Images {
			if c.Dest == "" {
				continue
			}
			ops = append(ops, Op{
				Row:     r,
				Rel:     r.Rel,
				Src:     filepath.Join(p.Opts.Source, c.Rel),
				Dst:     filepath.Join(p.Opts.Dest, c.Dest),
				Size:    c.Size,
				Sidecar: true,
			})
		}
	}
	return ops
}

// WriteText writes the plan as "source → destination" lines and a summary.
func (p *Plan) WriteText(w io.Writer) error {
	p.Sync()
	for _, r := range p.Rows {
		if _, err := fmt.Fprintf(w, "%s → %s\n", r.Rel, r.Text()); err != nil {
			return err
		}
		if id := r.Identity(); id != nil && id.Detail != "" {
			if _, err := fmt.Fprintf(w, "    [%s]\n", id.Detail); err != nil {
				return err
			}
		}
		for i, c := range r.Result.Candidates {
			if r.Identity() != nil {
				break
			}
			if _, err := fmt.Fprintf(w, "    candidate %d: %s (%d) [%s]\n", i+1, c.Title, c.Year, c.Detail); err != nil {
				return err
			}
		}
		for _, wr := range r.Warnings {
			if _, err := fmt.Fprintf(w, "    ⚠ %s: %s\n", wr.Rel, wr.Text); err != nil {
				return err
			}
		}
		for _, cv := range r.Images {
			line := fmt.Sprintf("    ↳ %s → %s\n", cv.Rel, cv.Dest)
			if cv.Note != "" {
				line = fmt.Sprintf("    ⚠ %s: %s\n", cv.Rel, cv.Note)
			}
			if _, err := io.WriteString(w, line); err != nil {
				return err
			}
		}
	}
	c := p.Counts()
	if _, err := fmt.Fprintf(w, "\n%d files: %d matched, %d ambiguous, %d unmatched, %d failed, %d conflicts, %d warnings; %d ready (%s)\n",
		c.Total, c.Matched, c.Ambiguous, c.Unmatched, c.Failed, c.Conflicts, c.Warnings, c.Ready, HumanBytes(c.ReadyBytes)); err != nil {
		return err
	}
	var line string
	switch {
	case c.Others == 1:
		line = "1 other file (not a media file, a sidecar, or an album image) stays in the source\n"
	case c.Others > 1:
		line = fmt.Sprintf("%d other files (not media files, sidecars, or album images) stay in the source\n", c.Others)
	}
	_, err := io.WriteString(w, line)
	return err
}

// HumanBytes formats n bytes with a binary unit.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
