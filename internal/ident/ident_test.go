package ident

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.senan.xyz/taglib"

	"github.com/amwolff/jellybot/internal/media"
	"github.com/amwolff/jellybot/internal/oshash"
	"github.com/amwolff/jellybot/internal/provider/acoustid"
	"github.com/amwolff/jellybot/internal/provider/musicbrainz"
	"github.com/amwolff/jellybot/internal/provider/opensubtitles"
	"github.com/amwolff/jellybot/internal/provider/providertest"
	"github.com/amwolff/jellybot/internal/provider/srrdb"
	"github.com/amwolff/jellybot/internal/provider/tmdb"
	"github.com/amwolff/jellybot/internal/store"
)

// testFile writes a file of size bytes whose contents depend on seed.
func testFile(t *testing.T, dir, name string, seed byte, size int) File {
	t.Helper()
	data := bytes.Repeat([]byte{seed, seed + 1, seed + 2, 7}, size/4+1)[:size]
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return File{Path: path, Size: fi.Size(), ModTime: fi.ModTime(), Kind: media.Classify(name)}
}

func hashOf(t *testing.T, f File) string {
	t.Helper()
	h, _, err := oshash.File(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

func crcOf(t *testing.T, f File) string {
	t.Helper()
	data, err := os.ReadFile(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%08X", crc32.ChecksumIEEE(data))
}

type fakeAPI struct {
	mu     sync.Mutex
	calls  map[string]int
	routes map[string]string // path (with query for OpenSubtitles) → body
}

func (f *fakeAPI) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for k, v := range f.calls {
		if strings.HasPrefix(k, prefix) {
			n += v
		}
	}
	return n
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Path
	if strings.HasPrefix(key, "/os/") {
		key += "?" + r.URL.Query().Get("moviehash")
	}
	if strings.HasPrefix(key, "/acoustid/") {
		_ = r.ParseForm()
		key += "?" + r.PostForm.Get("fingerprint")
	}
	f.mu.Lock()
	f.calls[key]++
	body, ok := f.routes[key]
	f.mu.Unlock()

	if ok {
		_, _ = w.Write([]byte(body))
		return
	}
	switch {
	case strings.HasPrefix(key, "/os/"):
		_, _ = w.Write([]byte(`{"data":[]}`))
	case strings.HasPrefix(key, "/srr/search/"):
		_, _ = w.Write([]byte(`{"results":[],"resultsCount":0}`))
	case strings.HasPrefix(key, "/acoustid/"):
		_, _ = w.Write([]byte(`{"status":"ok","results":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func setup(t *testing.T) (*Identifier, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{calls: map[string]int{}, routes: map[string]string{}}
	srv := providertest.Server(t, api.ServeHTTP)
	p := providertest.Client(t)

	osc := opensubtitles.New(p, "k")
	osc.BaseURL = srv.URL + "/os"
	srr := srrdb.New(p)
	srr.BaseURL = srv.URL + "/srr"
	tm := tmdb.New(p, "k")
	tm.BaseURL = srv.URL + "/tmdb"
	ac := acoustid.New(p, "k")
	ac.BaseURL = srv.URL + "/acoustid"
	mb := musicbrainz.New(p)
	mb.BaseURL = srv.URL + "/mb"

	api.routes["/tmdb/movie/603"] = `{"id":603,"title":"The Matrix","release_date":"1999-03-30","imdb_id":"tt0133093"}`
	api.routes["/tmdb/movie/604"] = `{"id":604,"title":"The Matrix Reloaded","release_date":"2003-05-15","imdb_id":"tt0234215"}`
	api.routes["/tmdb/movie/431"] = `{"id":431,"title":"Cube","release_date":"1997-09-09","imdb_id":"tt0123755"}`
	api.routes["/tmdb/tv/1396"] = `{"id":1396,"name":"Breaking Bad","first_air_date":"2008-01-20"}`
	api.routes["/tmdb/tv/1396/season/1/episode/1"] = `{"id":62085,"name":"Pilot","season_number":1,"episode_number":1}`
	api.routes["/tmdb/find/tt0123755"] = `{"movie_results":[{"id":431}],"tv_results":[],"tv_episode_results":[]}`
	api.routes["/tmdb/find/tt0903747"] = `{"movie_results":[],"tv_results":[{"id":1396}],"tv_episode_results":[]}`
	api.routes["/tmdb/find/tt0133093"] = `{"movie_results":[{"id":603}],"tv_results":[],"tv_episode_results":[]}`

	return &Identifier{
		Store:         p.Store,
		OpenSubtitles: osc,
		SRRDB:         srr,
		TMDB:          tm,
		AcoustID:      ac,
		MusicBrainz:   mb,
	}, api
}

func osBody(features ...string) string {
	var data []string
	for _, f := range features {
		data = append(data, `{"attributes":{"moviehash_match":true,"feature_details":`+f+`}}`)
	}
	return `{"data":[` + strings.Join(data, ",") + `]}`
}

const (
	featureMatrix   = `{"feature_id":1,"feature_type":"Movie","title":"The Matrix","year":1999,"imdb_id":133093,"tmdb_id":603}`
	featureReloaded = `{"feature_id":2,"feature_type":"Movie","title":"The Matrix Reloaded","year":2003,"imdb_id":234215,"tmdb_id":604}`
	featurePilot    = `{"feature_id":3,"feature_type":"Episode","title":"Pilot","year":2008,"imdb_id":959621,"tmdb_id":62085,
		"parent_title":"Breaking Bad","parent_imdb_id":903747,"parent_tmdb_id":1396,"season_number":1,"episode_number":1}`
)

func TestVideoOpenSubtitlesMovie(t *testing.T) {
	x, api := setup(t)
	f := testFile(t, t.TempDir(), "the other movie with Mace Windu.mkv", 1, 300_000)
	api.routes["/os/subtitles?"+hashOf(t, f)] = osBody(featureMatrix, featureMatrix)

	var stages []string
	res, err := x.Identify(context.Background(), f, func(s string) { stages = append(stages, s) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Identity == nil {
		t.Fatalf("no identity: %+v", res)
	}
	id := *res.Identity
	if id.Kind != KindMovie || id.TMDBID != 603 || id.Title != "The Matrix" || id.Year != 1999 || id.Source != SourceOpenSubtitles {
		t.Fatalf("identity = %+v", id)
	}
	if !strings.Contains(id.Detail, "OpenSubtitles hash "+hashOf(t, f)) || !strings.Contains(id.Detail, "tmdb 603") {
		t.Fatalf("detail = %q", id.Detail)
	}
	if stages[0] != StageHashing || stages[1] != StageOpenSubtitles {
		t.Fatalf("stages = %v", stages)
	}

	// The second identification uses the recorded identity, not
	// OpenSubtitles.
	before := api.count("/os/")
	res, err = x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil || res.Identity.TMDBID != 603 {
		t.Fatalf("second Identify = %+v, %v", res, err)
	}
	if api.count("/os/") != before {
		t.Fatal("OpenSubtitles was called again")
	}

	// A refresh ignores the recorded identity and the cache.
	if _, err := x.Identify(store.WithRefresh(context.Background()), f, nil); err != nil {
		t.Fatal(err)
	}
	if api.count("/os/") != before+1 {
		t.Fatal("refresh did not call OpenSubtitles")
	}
}

func TestVideoOpenSubtitlesEpisode(t *testing.T) {
	x, api := setup(t)
	f := testFile(t, t.TempDir(), "ep1 lol.mkv", 2, 300_000)
	api.routes["/os/subtitles?"+hashOf(t, f)] = osBody(featurePilot)

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil {
		t.Fatalf("Identify = %+v, %v", res, err)
	}
	id := *res.Identity
	if id.Kind != KindEpisode || id.TMDBID != 1396 || id.Title != "Breaking Bad" || id.Year != 2008 ||
		id.Season != 1 || id.Episode != 1 || id.EpisodeTitle != "Pilot" {
		t.Fatalf("identity = %+v", id)
	}
}

func TestVideoAmbiguous(t *testing.T) {
	x, api := setup(t)
	f := testFile(t, t.TempDir(), "which one.mkv", 3, 300_000)
	// Two subtitles link the file to The Matrix Reloaded, which then goes
	// first.
	api.routes["/os/subtitles?"+hashOf(t, f)] = osBody(featureMatrix, featureReloaded, featureReloaded)

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Identity != nil || len(res.Candidates) != 2 || !res.HasKey {
		t.Fatalf("result = %+v", res)
	}
	first, second := res.Candidates[0], res.Candidates[1]
	if first.Title != "The Matrix Reloaded" || first.Links != 2 || second.Title != "The Matrix" || second.Links != 1 {
		t.Fatalf("candidates = %+v", res.Candidates)
	}
	if want := "OpenSubtitles hash " + hashOf(t, f) + " (2 subtitles) → tmdb 604"; first.Detail != want {
		t.Fatalf("detail = %q, want %q", first.Detail, want)
	}
	if !strings.Contains(second.Detail, "(1 subtitle) → tmdb 603") {
		t.Fatalf("detail = %q", second.Detail)
	}

	// The choice of the user becomes the identity.
	if err = x.Choose(res.Key, second); err != nil {
		t.Fatal(err)
	}
	res, err = x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil || res.Identity.TMDBID != 603 || res.Identity.Source != SourceUser {
		t.Fatalf("after Choose = %+v, %v", res, err)
	}
}

func TestVideoAmbiguousSameTitle(t *testing.T) {
	x, api := setup(t)
	f := testFile(t, t.TempDir(), "matrix.mkv", 11, 300_000)
	// The second feature has no TMDB ID, but its IMDb ID gives the same
	// movie: that is one candidate, not two.
	api.routes["/os/subtitles?"+hashOf(t, f)] = osBody(featureMatrix,
		`{"feature_id":7,"feature_type":"Movie","title":"The Matrix","year":1999,"imdb_id":133093}`)

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil {
		t.Fatalf("Identify = %+v, %v", res, err)
	}
	if id := res.Identity; id.TMDBID != 603 || id.Links != 2 || !strings.Contains(id.Detail, "(2 subtitles)") {
		t.Fatalf("identity = %+v", id)
	}
}

func TestVideoIMDbCrossCheck(t *testing.T) {
	const (
		// TMDB says that movie 604 is tt0234215.
		reloadedBadIMDb = `{"feature_id":4,"feature_type":"Movie","title":"The Matrix Reloaded","year":2003,"imdb_id":999999,"tmdb_id":604}`
		matrixBadIMDb   = `{"feature_id":5,"feature_type":"Movie","title":"The Matrix","year":1999,"imdb_id":888888,"tmdb_id":603}`
		// TMDB gives no IMDb ID for movie 605.
		noTMDBIMDb = `{"feature_id":6,"feature_type":"Movie","title":"Unknown","year":2000,"imdb_id":777777,"tmdb_id":605}`
		// TMDB says that series 1397 is tt1111111.
		pilotBadIMDb = `{"feature_id":8,"feature_type":"Episode","title":"Pilot","parent_title":"Other Show",
			"parent_imdb_id":903747,"parent_tmdb_id":1397,"season_number":1,"episode_number":1}`
	)

	tests := []struct {
		name     string
		features []string
		// want is the TMDB ID of the identity, or 0 for an ambiguous
		// result with wantCands candidates.
		want      int
		wantCands int
		// wantNote is in the detail of each result.
		wantNote string
	}{
		{"movie", []string{featureMatrix, reloadedBadIMDb}, 603, 0, "; the IMDb check dropped 1 candidate) → tmdb 603"},
		{"no IMDb ID at TMDB", []string{featureMatrix, reloadedBadIMDb, noTMDBIMDb}, 0, 2, "the IMDb check dropped 1 candidate"},
		{"each is a mismatch", []string{matrixBadIMDb, reloadedBadIMDb}, 0, 2, "subtitle)"},
		{"one candidate", []string{reloadedBadIMDb}, 604, 0, "(1 subtitle) → tmdb 604"},
		{"episode", []string{pilotBadIMDb, featurePilot}, 1396, 0, "the IMDb check dropped 1 candidate"},
	}
	for i, tt := range tests {
		for _, check := range []bool{false, true} {
			x, api := setup(t)
			x.CrossCheckIMDb = check
			api.routes["/tmdb/movie/605"] = `{"id":605,"title":"Unknown","release_date":"2000-01-01"}`
			api.routes["/tmdb/tv/1396/external_ids"] = `{"id":1396,"imdb_id":"tt0903747"}`
			api.routes["/tmdb/tv/1397"] = `{"id":1397,"name":"Other Show","first_air_date":"2010-01-01"}`
			api.routes["/tmdb/tv/1397/external_ids"] = `{"id":1397,"imdb_id":"tt1111111"}`
			f := testFile(t, t.TempDir(), "x.mkv", byte(20+i), 300_000)
			api.routes["/os/subtitles?"+hashOf(t, f)] = osBody(tt.features...)

			res, err := x.Identify(context.Background(), f, nil)
			if err != nil {
				t.Fatalf("%s (check %v): %v", tt.name, check, err)
			}
			// Only the check of an episode needs the external IDs.
			externalIDs := api.count("/tmdb/tv/1396/external_ids") + api.count("/tmdb/tv/1397/external_ids")
			if wantCalls := check && tt.name == "episode"; (externalIDs > 0) != wantCalls {
				t.Errorf("%s (check %v): %d external ID requests", tt.name, check, externalIDs)
			}
			if !check {
				// Without the check, each feature is a candidate.
				if n := len(tt.features); n > 1 && len(res.Candidates) != n || n == 1 && res.Identity == nil {
					t.Errorf("%s without the check: %+v", tt.name, res)
				}
				continue
			}

			var details []string
			switch {
			case tt.want != 0 && (res.Identity == nil || res.Identity.TMDBID != tt.want):
				t.Errorf("%s: result = %+v, want TMDB ID %d", tt.name, res, tt.want)
				continue
			case tt.want != 0:
				details = append(details, res.Identity.Detail)
			case len(res.Candidates) != tt.wantCands:
				t.Errorf("%s: result = %+v, want %d candidates", tt.name, res, tt.wantCands)
				continue
			}
			for _, c := range res.Candidates {
				details = append(details, c.Detail)
			}
			for _, d := range details {
				if !strings.Contains(d, tt.wantNote) {
					t.Errorf("%s: detail = %q, want %q in it", tt.name, d, tt.wantNote)
				}
			}
		}
	}
}

func TestSameIMDb(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"tt0133093", "tt0133093", true},
		{"tt0133093", "tt133093", true},
		{"TT0133093", "tt0133093", true},
		{"tt0133093", "tt0234215", false},
		{"tt12801262", "tt12801262", true},
		{"nm0000206", "tt0000206", false},
	}
	for _, tt := range tests {
		if got := sameIMDb(tt.a, tt.b); got != tt.want {
			t.Errorf("sameIMDb(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestVideoSRRDBMovie(t *testing.T) {
	x, api := setup(t)
	f := testFile(t, t.TempDir(), "that cube thing.mkv", 4, 400_001)
	size := fmt.Sprint(f.Size)
	api.routes["/srr/search/archive-size:"+size] = `{"results":[
		{"release":"Other.Release-GRP","imdbId":"0000001"},
		{"release":"Cube.1997.720p.BluRay.X264-AMIABLE","imdbId":"0123755"}],"resultsCount":2}`
	api.routes["/srr/details/Other.Release-GRP"] = `{"archived-files":[{"name":"x.mkv","size":` + size + `,"crc":"00000000"}]}`
	api.routes["/srr/details/Cube.1997.720p.BluRay.X264-AMIABLE"] = `{"archived-files":[{"name":"cube.mkv","size":` + size + `,"crc":"` + crcOf(t, f) + `"}]}`

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil {
		t.Fatalf("Identify = %+v, %v", res, err)
	}
	id := *res.Identity
	if id.Kind != KindMovie || id.TMDBID != 431 || id.Title != "Cube" || id.Year != 1997 || id.Source != SourceSRRDB {
		t.Fatalf("identity = %+v", id)
	}
	if !strings.Contains(id.Detail, "Cube.1997.720p.BluRay.X264-AMIABLE") {
		t.Fatalf("detail = %q", id.Detail)
	}

	// The CRC32 is in the memo now.
	st, ok, err := x.Store.Stat(f.Path)
	if err != nil || !ok || st.CRC32 == nil {
		t.Fatalf("stat memo = %+v, %v, %v", st, ok, err)
	}
}

func TestVideoSRRDBEpisode(t *testing.T) {
	x, api := setup(t)
	f := testFile(t, t.TempDir(), "bb.mkv", 5, 400_003)
	size := fmt.Sprint(f.Size)
	api.routes["/srr/search/archive-size:"+size] = `{"results":[{"release":"Breaking.Bad.S01E01.720p.BluRay.x264-GRP","imdbId":"0903747"}],"resultsCount":1}`
	api.routes["/srr/details/Breaking.Bad.S01E01.720p.BluRay.x264-GRP"] = `{"archived-files":[{"name":"bb.mkv","size":` + size + `,"crc":"` + crcOf(t, f) + `"}]}`

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil {
		t.Fatalf("Identify = %+v, %v", res, err)
	}
	id := *res.Identity
	if id.Kind != KindEpisode || id.TMDBID != 1396 || id.Season != 1 || id.Episode != 1 || id.EpisodeTitle != "Pilot" {
		t.Fatalf("identity = %+v", id)
	}
}

func TestVideoSRRDBTooManyResults(t *testing.T) {
	x, api := setup(t)
	f := testFile(t, t.TempDir(), "common.mkv", 6, 200_000)
	api.routes["/srr/search/archive-size:200000"] = `{"results":[{"release":"A-B"}],"resultsCount":3380}`

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity != nil {
		t.Fatalf("Identify = %+v, %v", res, err)
	}
	if !strings.Contains(res.Reason, "3380 releases") {
		t.Fatalf("reason = %q", res.Reason)
	}
	if api.count("/srr/details/") != 0 {
		t.Fatal("details were fetched")
	}
}

func TestVideoUnmatched(t *testing.T) {
	x, _ := setup(t)
	dir := t.TempDir()

	res, err := x.Identify(context.Background(), testFile(t, dir, "home video 2014.mp4", 7, 300_000), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Identity != nil || res.Reason != "OpenSubtitles: no match; srrDB: no match" {
		t.Fatalf("result = %+v", res)
	}

	res, err = x.Identify(context.Background(), testFile(t, dir, "tiny.mkv", 8, 1000), nil)
	if err != nil || res.Reason != "file is smaller than 128 KiB" {
		t.Fatalf("tiny = %+v, %v", res, err)
	}

	x.TMDB = nil
	res, err = x.Identify(context.Background(), testFile(t, dir, "x.mkv", 9, 300_000), nil)
	if err != nil || !strings.HasPrefix(res.Reason, "no TMDB key") {
		t.Fatalf("no TMDB = %+v, %v", res, err)
	}
}

func TestVideoNoOpenSubtitlesKey(t *testing.T) {
	x, _ := setup(t)
	x.OpenSubtitles = nil
	res, err := x.Identify(context.Background(), testFile(t, t.TempDir(), "x.mkv", 10, 300_000), nil)
	if err != nil || res.Reason != "no OpenSubtitles key; srrDB: no match" {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

// writeWAV writes ten seconds of silent 8 kHz mono PCM.
func writeWAV(t *testing.T, path string) File {
	t.Helper()
	return writeWAVOf(t, path, 10, 0)
}

// writeWAVOf writes 8 kHz mono PCM of the given length. The samples depend
// on seed, so that files of the same length have different hashes.
func writeWAVOf(t *testing.T, path string, seconds int, seed byte) File {
	t.Helper()
	const rate = 8000
	size := seconds * rate * 2
	data := bytes.Repeat([]byte{seed}, size)
	var b []byte
	b = append(b, "RIFF"...)
	b = binary.LittleEndian.AppendUint32(b, uint32(36+size)) //nolint:gosec // a small test file
	b = append(b, "WAVEfmt "...)
	b = binary.LittleEndian.AppendUint32(b, 16)
	b = binary.LittleEndian.AppendUint16(b, 1)
	b = binary.LittleEndian.AppendUint16(b, 1)
	b = binary.LittleEndian.AppendUint32(b, rate)
	b = binary.LittleEndian.AppendUint32(b, rate*2)
	b = binary.LittleEndian.AppendUint16(b, 2)
	b = binary.LittleEndian.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = binary.LittleEndian.AppendUint32(b, uint32(size)) //nolint:gosec // a small test file
	b = append(b, data...)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return File{Path: path, Size: fi.Size(), ModTime: fi.ModTime(), Kind: media.Audio}
}

func TestAudioTags(t *testing.T) {
	x, _ := setup(t)
	f := writeWAV(t, filepath.Join(t.TempDir(), "banger lol.wav"))
	if err := taglib.WriteTags(f.Path, map[string][]string{
		taglib.Artist: {"Daft Punk"}, taglib.Album: {"Discovery"}, taglib.Title: {"One More Time"},
		taglib.TrackNumber: {"1"}, taglib.Date: {"2001"},
	}, 0); err != nil {
		t.Fatal(err)
	}

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil {
		t.Fatalf("Identify = %+v, %v", res, err)
	}
	id := *res.Identity
	if id.Kind != KindTrack || id.Artist != "Daft Punk" || id.Album != "Discovery" || id.TrackTitle != "One More Time" ||
		id.Track != 1 || id.Year != 2001 || id.Source != SourceTags {
		t.Fatalf("identity = %+v", id)
	}
}

func TestAudioUntagged(t *testing.T) {
	x, _ := setup(t)
	f := writeWAV(t, filepath.Join(t.TempDir(), "mystery.wav"))

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil || res.Reason != "incomplete tags; install fpcalc for fingerprints" {
		t.Fatalf("no fpcalc = %+v, %v", res, err)
	}

	x.FPCalc = "/bin/true"
	x.AcoustID = nil
	res, err = x.Identify(context.Background(), f, nil)
	if err != nil || res.Reason != "incomplete tags; no AcoustID key" {
		t.Fatalf("no AcoustID = %+v, %v", res, err)
	}
}

// fakeFPCalc writes a script that stands in for fpcalc and returns its path.
func fakeFPCalc(t *testing.T, dir string, seconds int, fingerprint string) string {
	t.Helper()
	path := filepath.Join(dir, "fpcalc")
	script := fmt.Sprintf("#!/bin/sh\necho '{\"duration\": %d.0, \"fingerprint\": %q}'\n", seconds, fingerprint)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	return path
}

func TestAudioAcoustID(t *testing.T) {
	x, api := setup(t)
	dir := t.TempDir()
	f := writeWAV(t, filepath.Join(dir, "mystery.wav"))

	fake := fakeFPCalc(t, dir, 10, "AQAAmystery")
	x.FPCalc = fake

	api.routes["/acoustid/lookup?AQAAmystery"] = `{"status":"ok","results":[{"id":"a","score":0.95,"recordings":[{"id":"rec-1"}]}]}`
	api.routes["/mb/recording/rec-1"] = `{"id":"rec-1","title":"One More Time","artist-credit":[{"name":"Daft Punk","joinphrase":""}],
		"releases":[
		 {"id":"rel-comp","title":"Hits","status":"Official","date":"1999","artist-credit":[{"name":"Various Artists","joinphrase":""}],
		  "release-group":{"primary-type":"Album","secondary-types":["Compilation"]},
		  "media":[{"position":1,"track-count":20,"tracks":[{"number":"5","position":5,"title":"One More Time"}]}]},
		 {"id":"rel-album","title":"Discovery","status":"Official","date":"2001-03-12","artist-credit":[{"name":"Daft Punk","joinphrase":""}],
		  "release-group":{"primary-type":"Album","secondary-types":[]},
		  "media":[{"position":1,"track-count":14,"tracks":[{"number":"1","position":1,"title":"One More Time"}]}]}]}`
	api.routes["/mb/release/rel-album"] = `{"media":[{"position":1}]}`

	res, err := x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil {
		t.Fatalf("Identify = %+v, %v", res, err)
	}
	id := *res.Identity
	if id.Kind != KindTrack || id.Artist != "Daft Punk" || id.Album != "Discovery" || id.Year != 2001 ||
		id.Track != 1 || id.Disc != 1 || id.DiscTotal != 1 || id.MBRelease != "rel-album" || id.Source != SourceAcoustID {
		t.Fatalf("identity = %+v", id)
	}

	// The second identification uses the recorded identity and does not
	// call AcoustID.
	if err = os.Remove(fake); err != nil {
		t.Fatal(err)
	}
	x.FPCalc = "/nonexistent/fpcalc"
	before := api.count("/acoustid/")
	res, err = x.Identify(context.Background(), f, nil)
	if err != nil || res.Identity == nil || res.Identity.MBRelease != "rel-album" {
		t.Fatalf("second Identify = %+v, %v", res, err)
	}
	if api.count("/acoustid/") != before {
		t.Fatal("AcoustID was called again")
	}
}

func TestAudioAcoustIDUnmatched(t *testing.T) {
	x, api := setup(t)
	dir := t.TempDir()
	f := writeWAV(t, filepath.Join(dir, "mystery.wav"))

	const rec = `,"recordings":[{"id":"rec-1"}]}`
	tests := []struct {
		name     string
		seconds  int
		results  string
		minScore float64
		want     string
	}{
		{"unknown", 200, ``, 0, "AcoustID: no match"},
		{"too short", 4, ``, 0, "AcoustID: no match (the track is too short for AcoustID)"},
		{"no recording", 200, `{"id":"a","score":0.98}`, 0, "AcoustID: the match has no MusicBrainz recording"},
		{"below the default", 200, `{"id":"a","score":0.899` + rec, 0, "AcoustID: the best match is 89%, the minimum is 90%"},
		{"below the minimum", 200, `{"id":"a","score":0.95` + rec, 0.975, "AcoustID: the best match is 95%, the minimum is 97.5%"},
		{"only a weak match has a recording", 200, `{"id":"a","score":0.98},{"id":"b","score":0.6` + rec, 0, "AcoustID: the best match is 60%, the minimum is 90%"},
	}
	for i, tt := range tests {
		fp := fmt.Sprintf("AQAAcase%d", i)
		x.FPCalc = fakeFPCalc(t, dir, tt.seconds, fp)
		x.MinAcoustIDScore = tt.minScore
		api.routes["/acoustid/lookup?"+fp] = `{"status":"ok","results":[` + tt.results + `]}`

		res, err := x.Identify(context.Background(), f, nil)
		if err != nil || res.Identity != nil || res.Reason != tt.want {
			t.Errorf("%s: Identify = %+v, %v; want the reason %q", tt.name, res, err, tt.want)
		}
	}
}

func TestAudioAcoustIDMinScore(t *testing.T) {
	x, api := setup(t)
	dir := t.TempDir()
	f := writeWAV(t, filepath.Join(dir, "mystery.wav"))
	x.FPCalc = fakeFPCalc(t, dir, 200, "AQAAlow")

	api.routes["/acoustid/lookup?AQAAlow"] = `{"status":"ok","results":[{"id":"a","score":0.8,"recordings":[{"id":"rec-1"}]}]}`
	api.routes["/mb/recording/rec-1"] = `{"id":"rec-1","title":"T","artist-credit":[{"name":"A","joinphrase":""}],
		"releases":[{"id":"rel-1","title":"B","status":"Official","date":"2001","artist-credit":[{"name":"A","joinphrase":""}],
		 "release-group":{"primary-type":"Album","secondary-types":[]},
		 "media":[{"position":1,"track-count":1,"tracks":[{"number":"1","position":1,"title":"T"}]}]}]}`
	api.routes["/mb/release/rel-1"] = `{"media":[{"position":1}]}`

	identify := func(minScore float64) Result {
		t.Helper()
		x.MinAcoustIDScore = minScore
		res, err := x.Identify(context.Background(), f, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if identify(0).Identity != nil {
		t.Fatal("the default minimum accepted a score of 0.8")
	}
	res := identify(0.8)
	if res.Identity == nil {
		t.Fatalf("a minimum of 0.8 refused a score of 0.8: %q", res.Reason)
	}
	// The identity is now on record, with its score.
	if identify(0).Identity != nil {
		t.Fatal("the default minimum accepted a record with a score of 0.8")
	}
	if id := identify(0.7).Identity; id == nil || !strings.HasPrefix(id.Detail, "recorded identity") {
		t.Fatalf("a minimum of 0.7 did not use the record: %+v", id)
	}
}

func TestChooseRelease(t *testing.T) {
	track := []musicbrainz.Medium{{Position: 1, Tracks: []musicbrainz.Track{{Position: 1}}}}
	rel := func(id, title, status, date, primary string, secondary ...string) musicbrainz.Release {
		return musicbrainz.Release{ID: id, Title: title, Status: status, Date: date, PrimaryType: primary,
			SecondaryTypes: secondary, Media: track}
	}
	releases := []musicbrainz.Release{
		rel("e", "Bootleg", "Bootleg", "1990", "Album"),
		rel("d", "Single", "Official", "2000", "Single"),
		rel("c", "Hits", "Official", "1995", "Album", "Compilation"),
		rel("b", "Discovery", "Official", "", "Album"),
		rel("a", "Discovery", "Official", "2001-03-12", "Album"),
		rel("z", "Discovery (Remaster)", "Official", "2001-03-12", "Album"),
		{ID: "0", Title: "No track", Status: "Official", Date: "1980", PrimaryType: "Album"},
	}

	tests := []struct {
		hint string
		want string
	}{
		{"", "a"},
		{"hits", "c"},
		{"Bootleg", "e"},
		{"Unknown Album", "a"},
	}
	for _, tt := range tests {
		got, ok := ChooseRelease(releases, tt.hint)
		if !ok || got.ID != tt.want {
			t.Errorf("ChooseRelease(hint %q) = %q, want %q", tt.hint, got.ID, tt.want)
		}
	}

	if _, ok := ChooseRelease(releases[6:], ""); ok {
		t.Error("ChooseRelease accepted a release without the track")
	}
}

func TestEpisodeTag(t *testing.T) {
	tests := map[string][]string{
		"Breaking.Bad.S01E01.720p.BluRay.x264-GRP": {"01", "01"},
		"show.s10e105.hdtv-x":                      {"10", "105"},
		"Show.S02E03E04.720p-GRP":                  {"02", "03"},
		"Movie.2001.720p-GRP":                      nil,
	}
	for in, want := range tests {
		m := episodeTag.FindStringSubmatch(in)
		if want == nil {
			if m != nil {
				t.Errorf("%q matched %v", in, m)
			}
			continue
		}
		if m == nil || m[1] != want[0] || m[2] != want[1] {
			t.Errorf("%q = %v, want %v", in, m, want)
		}
	}
}
