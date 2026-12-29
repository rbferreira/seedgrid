package wishlist_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rbferreira/seedgrid/control-plane/internal/settings"
	"github.com/rbferreira/seedgrid/control-plane/internal/unit3d"
	"github.com/rbferreira/seedgrid/control-plane/internal/wishlist"
)

// wlKey identifies a tracker's catalog for a movie: the key of the fake Catalog's maps and of
// the query count.
func wlKey(trackerID string, tmdbID int) string {
	return fmt.Sprintf("%s/%d", trackerID, tmdbID)
}

// wlValidTorrent returns a minimal .torrent valid for torrentfile.Parse.
func wlValidTorrent(name string) []byte {
	return []byte(fmt.Sprintf("d4:infod4:name%d:%see", len(name), name))
}

// wlCatalog is the fake Catalog: it returns what the test planted and COUNTS the queries, to
// prove who was queried and who left the cycle. Guarded by a mutex for concurrent scenarios
// (simultaneous CheckItem).
type wlCatalog struct {
	mu          sync.Mutex
	trackers    []wishlist.TrackerRef
	rels        map[string][]wishlist.Release // wlKey(tracker, tmdb) → catalog
	incomplete  map[string]bool               // wlKey(tracker, tmdb) or trackerID → incomplete listing
	errs        map[string]error              // trackerID → query error
	cats        map[string][]int              // trackerID → movie categories; absent = the profile does not say
	catErr      map[string]error              // trackerID → error in MovieCategoryIDs
	fetchErr    map[string]error              // trackerID/releaseID → .torrent error
	fetchData   map[string][]byte             // trackerID/releaseID → raw .torrent bytes (override)
	latest      map[string][]wishlist.Release // trackerID → first page of the catalog
	onReleases  func(tr wishlist.TrackerRef, tmdbID int)
	onFetch     func(tr wishlist.TrackerRef, r wishlist.Release)
	calls       map[string]int
	fetched     []string
	fetchedRels []wishlist.Release
}

func newWlCatalog(trs ...wishlist.TrackerRef) *wlCatalog {
	return &wlCatalog{
		trackers:   trs,
		rels:       map[string][]wishlist.Release{},
		latest:     map[string][]wishlist.Release{},
		incomplete: map[string]bool{},
		errs:       map[string]error{},
		cats:       map[string][]int{},
		catErr:     map[string]error{},
		fetchErr:   map[string]error{},
		fetchData:  map[string][]byte{},
		calls:      map[string]int{},
	}
}

func (c *wlCatalog) Trackers(context.Context) ([]wishlist.TrackerRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]wishlist.TrackerRef(nil), c.trackers...), nil
}

func (c *wlCatalog) Releases(_ context.Context, tr wishlist.TrackerRef, tmdbID, _ int, _ time.Duration) ([]wishlist.Release, bool, error) {
	c.mu.Lock()
	k := wlKey(tr.ID, tmdbID)
	c.calls[k]++
	hook := c.onReleases
	err := c.errs[tr.ID]
	rels := append([]wishlist.Release(nil), c.rels[k]...)
	complete := !c.incomplete[k] && !c.incomplete[tr.ID]
	c.mu.Unlock()

	if hook != nil {
		hook(tr, tmdbID)
	}
	if err != nil {
		return nil, false, err
	}
	return rels, complete, nil
}

func (c *wlCatalog) Latest(_ context.Context, tr wishlist.TrackerRef) ([]wishlist.Release, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.errs[tr.ID]; err != nil {
		return nil, err
	}
	return append([]wishlist.Release(nil), c.latest[tr.ID]...), nil
}

func (c *wlCatalog) MovieCategoryIDs(_ context.Context, tr wishlist.TrackerRef) ([]int, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.catErr[tr.ID]; err != nil {
		return nil, false, err
	}
	ids, known := c.cats[tr.ID]
	return ids, known, nil
}

func (c *wlCatalog) FetchTorrent(_ context.Context, tr wishlist.TrackerRef, r wishlist.Release) ([]byte, error) {
	c.mu.Lock()
	k := tr.ID + "/" + r.ID
	c.fetched = append(c.fetched, k)
	c.fetchedRels = append(c.fetchedRels, r)
	hook := c.onFetch
	err := c.fetchErr[k]
	raw, hasRaw := c.fetchData[k]
	c.mu.Unlock()

	if hook != nil {
		hook(tr, r)
	}
	if err != nil {
		return nil, err
	}
	if hasRaw {
		return raw, nil
	}
	return wlValidTorrent(r.ID), nil
}

// wlAdder is the fake Adder. The hook runs INSIDE AddFile: it is the scenario where the
// operator cancels the item between the reread and MarkGrabbed.
type wlAdder struct {
	mu     sync.Mutex
	result wishlist.AddResult
	err    error
	before func()
	fn     func([]byte) (wishlist.AddResult, error)
	calls  int
}

func (a *wlAdder) AddFile(_ context.Context, data []byte) (wishlist.AddResult, error) {
	a.mu.Lock()
	a.calls++
	before := a.before
	fn := a.fn
	res := a.result
	err := a.err
	a.mu.Unlock()

	if before != nil {
		before()
	}
	if fn != nil {
		return fn(data)
	}
	if err != nil {
		return wishlist.AddResult{}, err
	}
	return res, nil
}

type wlGrabCall struct {
	it          wishlist.Item
	r           wishlist.Release
	trackerName string
	torrentID   string
}

type wlNewsCall struct {
	it          wishlist.Item
	r           wishlist.Release
	trackerName string
}

type wlSummaryCall struct {
	it           wishlist.Item
	count        int
	trackerNames []string
}

type wlRefusedCall struct {
	it           wishlist.Item
	refused      []wishlist.Rejection
	trackerNames []string
}

// wlAnnouncer keeps every call with its full arguments, to validate count, content and absence
// of secrets (DownloadLink/passkey).
type wlAnnouncer struct {
	mu        sync.Mutex
	grabs     []wlGrabCall
	news      []wlNewsCall
	summaries []wlSummaryCall
	refused   []wlRefusedCall
	orphaned  []wlGrabCall
}

func (a *wlAnnouncer) Grabbed(_ context.Context, it wishlist.Item, r wishlist.Release, trackerName, torrentID string) {
	a.mu.Lock()
	a.grabs = append(a.grabs, wlGrabCall{it: it, r: r, trackerName: trackerName, torrentID: torrentID})
	a.mu.Unlock()
}

func (a *wlAnnouncer) NewRelease(_ context.Context, it wishlist.Item, r wishlist.Release, trackerName string) {
	a.mu.Lock()
	a.news = append(a.news, wlNewsCall{it: it, r: r, trackerName: trackerName})
	a.mu.Unlock()
}

func (a *wlAnnouncer) NewReleasesSummary(_ context.Context, it wishlist.Item, count int, trackerNames []string) {
	a.mu.Lock()
	a.summaries = append(a.summaries, wlSummaryCall{
		it:           it,
		count:        count,
		trackerNames: append([]string(nil), trackerNames...),
	})
	a.mu.Unlock()
}

func (a *wlAnnouncer) Refused(_ context.Context, it wishlist.Item, refused []wishlist.Rejection, trackerNames []string) {
	a.mu.Lock()
	a.refused = append(a.refused, wlRefusedCall{it: it, refused: refused, trackerNames: trackerNames})
	a.mu.Unlock()
}

func (a *wlAnnouncer) Orphaned(_ context.Context, it wishlist.Item, r wishlist.Release, trackerName, torrentID string) {
	a.mu.Lock()
	a.orphaned = append(a.orphaned, wlGrabCall{it: it, r: r, trackerName: trackerName, torrentID: torrentID})
	a.mu.Unlock()
}

// wlNewWorker builds the Worker with the fake dependencies. The pause between queries is
// zeroed so the test does not wait; the other tunables stay at the catalog default.
func wlNewWorker(svc *wishlist.Service, cat *wlCatalog, add *wlAdder, ann *wlAnnouncer, extra map[string]string) *wishlist.Worker {
	ov := map[string]string{"wishlist.request_pause": "0s"}
	for k, v := range extra {
		ov[k] = v
	}
	return wishlist.NewWorker(svc, cat, add, ann, slog.New(slog.NewTextHandler(io.Discard, nil)), settings.NewForTest(ov))
}

// wlIsolateQueue removes the items left by other tests so this one's cycle only sees what it
// created (the test database is shared). Call it BEFORE creating the items.
func wlIsolateQueue(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE wishlist_items SET deleted_at = now() WHERE deleted_at IS NULL`); err != nil {
		t.Fatalf("isolating the cycle queue: %v", err)
	}
}

// wlRun starts Run and only returns after the initial cycle: an item created from here on is
// served only by the immediate check queue.
func wlRun(t *testing.T, w *wishlist.Worker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan struct{}, 1)
	go w.Run(ctx, func() {
		select {
		case ready <- struct{}{}:
		default:
		}
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the initial cycle of Run did not finish")
	}
}

// wlRel builds a release of the item's work: right TMDB id and year, category 1, 3 seeders.
// The name is what the parser reads — without series or bad source marks.
func wlRel(trackerID, id, name string, gib int64, tmdbID, year int) wishlist.Release {
	return wishlist.Release{
		TrackerID: trackerID, ID: id, Name: name, CategoryID: 1,
		TMDBID: tmdbID, Year: year, SizeBytes: gib << 30, Seeders: 3,
	}
}

// wlMonitored adds a watch-only movie (WATCHING, notice on): nothing to download.
func wlMonitored(t *testing.T, svc *wishlist.Service, userID string, tmdbID int) wishlist.Item {
	t.Helper()
	it, _, err := svc.Add(context.Background(), wishlist.AddInput{
		TMDBID: tmdbID, Title: fmt.Sprintf("Movie %d", tmdbID), Year: 2026, WatchOnly: true,
	}, userID)
	if err != nil {
		t.Fatalf("Add watch_only: %v", err)
	}
	return it
}

// wlTorrent creates a real torrent (cluster → node → torrent) for the torrent_id FK: the
// GRABBED item points to it.
func wlTorrent(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	var clusterID, nodeID, torrentID string
	if err := pool.QueryRow(ctx, `INSERT INTO clusters (name) VALUES ($1) RETURNING id::text`,
		fmt.Sprintf("wl-cluster-%d", suffix)).Scan(&clusterID); err != nil {
		t.Fatalf("creating cluster: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO nodes (cluster_id, hostname, status) VALUES ($1, $2, 'ONLINE') RETURNING id::text`,
		clusterID, fmt.Sprintf("wl-node-%d", suffix)).Scan(&nodeID); err != nil {
		t.Fatalf("creating node: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO torrents (node_id, hash, name, status) VALUES ($1, $2, 'Torrent in the Cluster', 'SEEDING') RETURNING id::text`,
		nodeID, fmt.Sprintf("wlhash%d", suffix)).Scan(&torrentID); err != nil {
		t.Fatalf("creating torrent: %v", err)
	}
	return torrentID
}

// wlOutcome reads the item and returns the pair (last_result, last_detail) — what the operator
// sees.
func wlOutcome(t *testing.T, svc *wishlist.Service, id string) (string, string) {
	t.Helper()
	it, err := svc.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	result, detail := "", ""
	if it.LastResult != nil {
		result = *it.LastResult
	}
	if it.LastDetail != nil {
		detail = *it.LastDetail
	}
	return result, detail
}

// wlReason reads the item's last_reason and last_params — what the Portal phrases.
func wlReason(t *testing.T, svc *wishlist.Service, id string) (string, map[string]any) {
	t.Helper()
	it, err := svc.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	reason, params := "", map[string]any{}
	if it.LastReason != nil {
		reason = *it.LastReason
	}
	if len(it.LastParams) > 0 {
		if err := json.Unmarshal(it.LastParams, &params); err != nil {
			t.Fatalf("last_params %s: %v", it.LastParams, err)
		}
	}
	return reason, params
}

// wlWantReason compares the stored reason code and params, the latter as JSON.
func wlWantReason(t *testing.T, svc *wishlist.Service, id, reason, params string) {
	t.Helper()
	gotReason, got := wlReason(t, svc, id)
	want := map[string]any{}
	if err := json.Unmarshal([]byte(params), &want); err != nil {
		t.Fatalf("want params: %v", err)
	}
	if gotReason != reason || !reflect.DeepEqual(got, want) {
		t.Errorf("reason = %q %v, want %q %v", gotReason, got, reason, want)
	}
}

// wlNoSecret checks that the stored text carries neither credential nor URL.
func wlNoSecret(t *testing.T, text string) {
	t.Helper()
	for _, forbidden := range []string{"SECRET", "KEY", "api_token=", "passkey=", "https://"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("text %q contains %q", text, forbidden)
		}
	}
}

// With a matching release, it downloads the SMALLEST: the item becomes GRABBED pointing to the
// torrent, records the name/size of the tracker's RELEASE and the fixed sentence, and ONE
// download announcement goes out.
func TestWorkerGrabsSmallestMatch(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	torrentID := wlTorrent(t, pool)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.2160p.WEB-DL-GRP", 20, it.TMDBID, 2026),
		wlRel(tr, "r2", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		wlRel(tr, "r3", "Movie.2026.720p.WEB-DL-GRP", 8, it.TMDBID, 2026),
	}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}}
	ann := &wlAnnouncer{}
	wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusGrabbed {
		t.Errorf("status = %q, want GRABBED", got.Status)
	}
	if got.GrabbedReleaseID == nil || *got.GrabbedReleaseID != "r2" {
		t.Errorf("grabbed_release_id = %v, want r2 (the smallest)", got.GrabbedReleaseID)
	}
	if got.GrabbedReleaseName == nil || *got.GrabbedReleaseName != "Movie.2026.1080p.WEB-DL-GRP" {
		t.Errorf("grabbed_release_name = %v, want the tracker's release name", got.GrabbedReleaseName)
	}
	if got.GrabbedSizeBytes == nil || *got.GrabbedSizeBytes != 5<<30 {
		t.Errorf("grabbed_size_bytes = %v, want %d", got.GrabbedSizeBytes, int64(5<<30))
	}
	if got.TorrentID == nil || *got.TorrentID != torrentID {
		t.Errorf("torrent_id = %v, want %s", got.TorrentID, torrentID)
	}
	if got.GrabbedTrackerID == nil || *got.GrabbedTrackerID != tr {
		t.Errorf("grabbed_tracker_id = %v, want %s", got.GrabbedTrackerID, tr)
	}
	if got.LastResult == nil || *got.LastResult != wishlist.ResultGrabbed || got.LastCheckedAt == nil {
		t.Errorf("last_result/last_checked_at = %v/%v, want grabbed and a date", got.LastResult, got.LastCheckedAt)
	}
	if wantDetail := "downloaded from Tracker A: Movie.2026.1080p.WEB-DL-GRP"; got.LastDetail == nil || *got.LastDetail != wantDetail {
		t.Errorf("last_detail = %v, want %q", got.LastDetail, wantDetail)
	}
	if add.calls != 1 || len(cat.fetched) != 1 || cat.fetched[0] != tr+"/r2" {
		t.Errorf("add.calls=%d fetched=%v, want one add and the .torrent of r2", add.calls, cat.fetched)
	}
	if len(ann.grabs) != 1 || ann.grabs[0].r.ID != "r2" || ann.grabs[0].trackerName != "Tracker A" || ann.grabs[0].torrentID != torrentID {
		t.Errorf("grabs = %+v, want only r2", ann.grabs)
	}
	if len(ann.news) != 0 {
		t.Errorf("news = %+v, an item without monitoring does not announce new releases", ann.news)
	}
	wlWantReason(t, svc, it.ID, wishlist.CheckGrabbed,
		`{"tracker":"Tracker A","release":"Movie.2026.1080p.WEB-DL-GRP"}`)
}

// Empty catalog for the movie: no_release, nothing downloaded.
func TestWorkerNoRelease(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	add := &wlAdder{}
	ann := &wlAnnouncer{}
	wlNewWorker(svc, cat, add, ann, nil).CheckItem(context.Background(), it.ID)

	result, detail := wlOutcome(t, svc, it.ID)
	if result != wishlist.ResultNoRelease {
		t.Errorf("last_result = %q, want no_release", result)
	}
	if !strings.Contains(detail, "no release") {
		t.Errorf("last_detail = %q, want the empty catalog summary", detail)
	}
	if add.calls != 0 || len(ann.grabs) != 0 {
		t.Errorf("add.calls=%d grabs=%+v, want nothing downloaded", add.calls, ann.grabs)
	}
	wlWantReason(t, svc, it.ID, wishlist.CheckNoRelease, `{}`)
}

// There are releases, none matches: no_match with the summary of the reasons, nothing
// downloaded.
func TestWorkerNoneMatches(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	tr := wlTracker(t, pool, userID)
	c := wishlist.Criteria{MinResolution: "2160p"}
	it := wlAdd(t, svc, userID, tmdb(1), &c)
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		wlRel(tr, "r2", "Movie.2026.720p.WEB-DL-GRP", 3, it.TMDBID, 2026),
	}
	add := &wlAdder{}
	wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil).CheckItem(context.Background(), it.ID)

	result, detail := wlOutcome(t, svc, it.ID)
	if result != wishlist.ResultNoMatch {
		t.Errorf("last_result = %q, want no_match", result)
	}
	if !strings.Contains(detail, "2 releases") || !strings.Contains(detail, "none matches") ||
		!strings.Contains(detail, "resolution out of range") {
		t.Errorf("last_detail = %q, want the summary of the 2 refused releases", detail)
	}
	if add.calls != 0 {
		t.Errorf("add.calls = %d, want 0", add.calls)
	}
	wlWantReason(t, svc, it.ID, wishlist.CheckNoMatch, `{"total":2,"counts":{"resolution":2}}`)
}

// Another work and a series episode are ignored BEFORE evaluation: the year differing by more
// than 1 and the SxxEyy mark in the name drop the release even with the right TMDB id.
func TestWorkerIgnoresOtherWorkAndSeries(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it, _, err := svc.Add(ctx, wishlist.AddInput{TMDBID: tmdb(1), Title: "2021 Movie", Year: 2021}, userID)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.1984.1080p.WEB-DL-GRP", 5, it.TMDBID, 1984),
		wlRel(tr, "r2", "Movie.2021.S01E02.1080p.WEB-DL-GRP", 3, it.TMDBID, 2021),
	}
	add := &wlAdder{}
	wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil).CheckItem(ctx, it.ID)

	result, _ := wlOutcome(t, svc, it.ID)
	if result != wishlist.ResultNoRelease {
		t.Errorf("last_result = %q, want no_release (nothing left after the work filter)", result)
	}
	if add.calls != 0 || len(cat.fetched) != 0 {
		t.Errorf("add.calls=%d fetched=%v, want nothing downloaded", add.calls, cat.fetched)
	}
}

// Category: a profile that says which categories are movies filters the rest; a profile that
// does not say does NOT filter (the smaller release wins, whatever its category).
func TestWorkerProfileMovieCategory(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	trA := wlTracker(t, pool, userID)
	trB := wlTracker(t, pool, userID)
	cat := newWlCatalog(wishlist.TrackerRef{ID: trA, Name: "With profile"}, wishlist.TrackerRef{ID: trB, Name: "Without profile"})
	cat.cats[trA] = []int{1}

	cA := wishlist.Criteria{TrackerIDs: []string{trA}}
	withProfile := wlAdd(t, svc, userID, tmdb(1), &cA)
	cB := wishlist.Criteria{TrackerIDs: []string{trB}}
	noProfile := wlAdd(t, svc, userID, tmdb(2), &cB)
	for _, tr := range []string{trA, trB} {
		for _, it := range []wishlist.Item{withProfile, noProfile} {
			rest := wlRel(tr, "outra", "Movie.2026.720p.WEB-DL-GRP", 1, it.TMDBID, 2026)
			rest.CategoryID = 2
			cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
				wlRel(tr, "movie", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026), rest,
			}
		}
	}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK}}
	w := wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil)
	w.CheckItem(ctx, withProfile.ID)
	w.CheckItem(ctx, noProfile.ID)

	for _, c := range []struct {
		it   wishlist.Item
		want string
	}{
		{withProfile, "movie"},
		{noProfile, "outra"},
	} {
		got, err := svc.Get(ctx, c.it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.GrabbedReleaseID == nil || *got.GrabbedReleaseID != c.want {
			t.Errorf("item %s: grabbed_release_id = %v, want %s", c.it.Title, got.GrabbedReleaseID, c.want)
		}
	}
}

// The tracker refused the first .torrent: the Worker tries the NEXT best release and
// downloads.
func TestWorkerDeniedTorrentTriesNext(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.720p.WEB-DL-GRP", 3, it.TMDBID, 2026),
		wlRel(tr, "r2", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	cat.fetchErr[tr+"/r1"] = &unit3d.DeniedError{FinalPath: "/login", Status: 200}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK}}
	ann := &wlAnnouncer{}
	wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

	if len(cat.fetched) != 2 || cat.fetched[0] != tr+"/r1" || cat.fetched[1] != tr+"/r2" {
		t.Errorf("fetched = %v, want r1 (refused) and then r2", cat.fetched)
	}
	if add.calls != 1 {
		t.Errorf("add.calls = %d, want 1 (only the release whose .torrent came)", add.calls)
	}
	if len(ann.grabs) != 1 || ann.grabs[0].r.ID != "r2" {
		t.Errorf("grabs = %+v, want r2", ann.grabs)
	}
}

// A tracker that answers with a rate limit on the listing leaves the REST of the cycle: the
// next item does not query it, and what failed shows in the reason of the other item (which
// had another tracker).
func TestWorkerLimitedTrackerLeavesCycle(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	wlIsolateQueue(t, pool)
	trA := wlTracker(t, pool, userID)
	trB := wlTracker(t, pool, userID)
	a := wlAdd(t, svc, userID, tmdb(1), nil)
	b := wlAdd(t, svc, userID, tmdb(2), nil)

	cat := newWlCatalog(wishlist.TrackerRef{ID: trA, Name: "Limited"}, wishlist.TrackerRef{ID: trB, Name: "Normal"})
	cat.errs[trA] = fmt.Errorf("querying catalog: %w", unit3d.ErrRateLimited)
	cat.rels[wlKey(trB, a.TMDBID)] = []wishlist.Release{wlRel(trB, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, a.TMDBID, 2026)}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK}}
	wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil).Sweep(ctx)

	if n := cat.calls[wlKey(trA, a.TMDBID)]; n != 1 {
		t.Errorf("queries to the limited tracker on the 1st item = %d, want 1", n)
	}
	if n := cat.calls[wlKey(trA, b.TMDBID)]; n != 0 {
		t.Errorf("queries to the limited tracker on the 2nd item = %d, want 0 (left the cycle)", n)
	}
	if cat.calls[wlKey(trB, a.TMDBID)] != 1 || cat.calls[wlKey(trB, b.TMDBID)] != 1 {
		t.Errorf("queries to the normal tracker = %v, want one per item", cat.calls)
	}
	got, err := svc.Get(ctx, a.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusGrabbed {
		t.Errorf("1st item = %q, want GRABBED (the other tracker answered)", got.Status)
	}
	result, detail := wlOutcome(t, svc, b.ID)
	if result != wishlist.ResultNoRelease {
		t.Errorf("2nd item last_result = %q, want no_release", result)
	}
	wlWantReason(t, svc, b.ID, wishlist.CheckNoRelease, `{"unanswered":["Limited"]}`)
	if !strings.HasSuffix(detail, " (no answer from: Limited)") {
		t.Errorf("2nd item last_detail = %q, want it to end saying which tracker did not answer", detail)
	}
}

// Monitored: the first check records the baseline WITHOUT announcing; the second, with a new
// release, announces ONCE; the third does not repeat. It advances last_checked_at through
// Touch without writing last_result/last_detail. Nothing is downloaded.
func TestWorkerMonitoredAnnouncesOnlyNew(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlMonitored(t, svc, userID, tmdb(1))
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	k := wlKey(tr, it.TMDBID)
	r1 := wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)
	r2 := wlRel(tr, "r2", "Movie.2026.2160p.WEB-DL-GRP", 20, it.TMDBID, 2026)
	cat.rels[k] = []wishlist.Release{r1}
	add := &wlAdder{}
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, add, ann, nil)

	w.CheckItem(ctx, it.ID)
	if len(ann.news) != 0 {
		t.Errorf("news = %+v, the baseline does not announce", ann.news)
	}
	seen, err := svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	if len(seen) != 1 || seen[0].ReleaseID != "r1" || seen[0].NotifiedAt != nil {
		t.Errorf("seen = %+v, want r1 recorded without a notice", seen)
	}
	baselines, err := svc.Baselined(ctx, it.ID)
	if err != nil {
		t.Fatalf("Baselined: %v", err)
	}
	if !baselines[tr] {
		t.Errorf("baselines = %v, want the tracker with a baseline", baselines)
	}

	cat.rels[k] = []wishlist.Release{r1, r2}
	w.CheckItem(ctx, it.ID)
	if len(ann.news) != 1 || ann.news[0].r.Name != r2.Name || ann.news[0].trackerName != "Tracker A" {
		t.Errorf("news = %+v, want one notice of the new release", ann.news)
	}

	w.CheckItem(ctx, it.ID)
	if len(ann.news) != 1 {
		t.Errorf("news = %+v, the same release does not announce twice", ann.news)
	}
	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusWatching || got.GrabbedAt != nil || add.calls != 0 {
		t.Errorf("item = %+v (add.calls=%d), monitored does not download", got, add.calls)
	}
	if got.LastCheckedAt == nil {
		t.Error("a monitored item without last_checked_at would come back to the queue every cycle")
	}
	if got.LastResult != nil || got.LastDetail != nil {
		t.Errorf("monitored changed last_result/last_detail = %v/%v, Touch must preserve them", got.LastResult, got.LastDetail)
	}
}

// A tracker that comes in later: the releases it already had are NOT news — the baseline is
// per tracker, and the first complete query records them silently.
func TestWorkerNewTrackerComesInSilently(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	trA := wlTracker(t, pool, userID)
	it := wlMonitored(t, svc, userID, tmdb(1))
	cat := newWlCatalog(wishlist.TrackerRef{ID: trA, Name: "Old"})
	k := wlKey(trA, it.TMDBID)
	cat.rels[k] = []wishlist.Release{wlRel(trA, "a1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)}
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)
	w.CheckItem(ctx, it.ID)

	trB := wlTracker(t, pool, userID)
	cat.trackers = append(cat.trackers, wishlist.TrackerRef{ID: trB, Name: "New"})
	old := wlRel(trB, "b1", "Movie.2026.720p.WEB-DL-GRP", 3, it.TMDBID, 2026)
	cat.rels[wlKey(trB, it.TMDBID)] = []wishlist.Release{old}
	w.CheckItem(ctx, it.ID)
	if len(ann.news) != 0 {
		t.Errorf("news = %+v, the catalog the new tracker already had is not news", ann.news)
	}

	newOne := wlRel(trB, "b2", "Movie.2026.2160p.WEB-DL-GRP", 20, it.TMDBID, 2026)
	cat.rels[wlKey(trB, it.TMDBID)] = []wishlist.Release{old, newOne}
	w.CheckItem(ctx, it.ID)
	if len(ann.news) != 1 || ann.news[0].r.Name != newOne.Name {
		t.Errorf("news = %+v, want only the release that showed up after the baseline", ann.news)
	}
}

// tracker_ids in the criteria restricts the trackers QUERIED: the other is not even called,
// although it has the release that would win.
func TestWorkerCriteriaRestrictTrackers(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	trA := wlTracker(t, pool, userID)
	trB := wlTracker(t, pool, userID)
	c := wishlist.Criteria{TrackerIDs: []string{trB}}
	it := wlAdd(t, svc, userID, tmdb(1), &c)
	cat := newWlCatalog(wishlist.TrackerRef{ID: trA, Name: "Outside"}, wishlist.TrackerRef{ID: trB, Name: "Chosen"})
	cat.rels[wlKey(trA, it.TMDBID)] = []wishlist.Release{wlRel(trA, "a1", "Movie.2026.480p.WEB-DL-GRP", 1, it.TMDBID, 2026)}
	cat.rels[wlKey(trB, it.TMDBID)] = []wishlist.Release{wlRel(trB, "b1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)}
	wlNewWorker(svc, cat, &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK}}, &wlAnnouncer{}, nil).CheckItem(ctx, it.ID)

	if n := cat.calls[wlKey(trA, it.TMDBID)]; n != 0 {
		t.Errorf("queries to the tracker outside the criteria = %d, want 0", n)
	}
	if n := cat.calls[wlKey(trB, it.TMDBID)]; n != 1 {
		t.Errorf("queries to the chosen tracker = %d, want 1", n)
	}
	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.GrabbedReleaseID == nil || *got.GrabbedReleaseID != "b1" {
		t.Errorf("grabbed_release_id = %v, want b1 (the chosen tracker's)", got.GrabbedReleaseID)
	}
}

// No secret in the stored reason: an adapter's error may bring the raw URL, and the query of
// the download_link carries the operator's api_token and passkey.
func TestWorkerReasonDoesNotLeakSecret(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	dirtyErr := fmt.Errorf(`downloading .torrent: Get "https://tracker.example/dl?api_token=SECRET&passkey=KEY": connection refused`)

	// .torrent failure: uses up the cycle's 3 attempts and records the last error.
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	var rels []wishlist.Release
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("r%d", i)
		rels = append(rels, wlRel(tr, id, "Movie.2026.1080p.WEB-DL-GRP"+id, int64(i), it.TMDBID, 2026))
		cat.fetchErr[tr+"/"+id] = dirtyErr
	}
	cat.rels[wlKey(tr, it.TMDBID)] = rels
	wlNewWorker(svc, cat, &wlAdder{}, &wlAnnouncer{}, nil).CheckItem(ctx, it.ID)
	if len(cat.fetched) != 3 {
		t.Errorf("fetched = %v, want the cycle's 3 attempts", cat.fetched)
	}
	result, detail := wlOutcome(t, svc, it.ID)
	if result != wishlist.ResultError {
		t.Errorf("last_result = %q, want error", result)
	}
	wlNoSecret(t, detail)

	wlWantReason(t, svc, it.ID, wishlist.CheckDownloadFailed,
		`{"detail":"downloading .torrent: Get \"…\": connection refused"}`)

	// Catalog query failure: every tracker failed for the item.
	other := wlAdd(t, svc, userID, tmdb(2), nil)
	cat2 := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat2.errs[tr] = dirtyErr
	wlNewWorker(svc, cat2, &wlAdder{}, &wlAnnouncer{}, nil).CheckItem(ctx, other.ID)
	result, detail = wlOutcome(t, svc, other.ID)
	if result != wishlist.ResultError {
		t.Errorf("last_result = %q, want error", result)
	}
	if !strings.Contains(detail, "no tracker answered") {
		t.Errorf("last_detail = %q, want it to say no tracker answered", detail)
	}
	wlNoSecret(t, detail)
	reason, params := wlReason(t, svc, other.ID)
	if reason != wishlist.CheckTrackersUnreachable {
		t.Errorf("last_reason = %q, want trackers_unreachable", reason)
	}
	wlNoSecret(t, fmt.Sprint(params))
}

// --- Scenarios F4c (1 to 17) ---

// Scenario 1: 50 watch-only items and 10 waiting, cap of 50 per cycle: in the second cycle the
// 10 waiting ones ARE checked because the monitored ones advanced last_checked_at. It also
// guarantees a monitored GRABBED advances last_checked_at without overwriting
// last_result/last_detail.
func TestWorkerMonitoredAdvanceAndQueueDoesNotStick(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	wlIsolateQueue(t, pool)
	tr := wlTracker(t, pool, userID)

	var watching []wishlist.Item
	for i := 1; i <= 50; i++ {
		watching = append(watching, wlMonitored(t, svc, userID, tmdb(i)))
	}
	var waiting []wishlist.Item
	for i := 51; i <= 60; i++ {
		waiting = append(waiting, wlAdd(t, svc, userID, tmdb(i), nil))
	}

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	w := wlNewWorker(svc, cat, &wlAdder{}, &wlAnnouncer{}, map[string]string{
		"wishlist.max_items_per_cycle": "50",
	})

	// 1st cycle: checks the 50 WATCHING (created first).
	w.Sweep(ctx)
	for _, it := range watching {
		if n := cat.calls[wlKey(tr, it.TMDBID)]; n != 1 {
			t.Fatalf("WATCHING %d: queries after the 1st cycle = %d, want 1", it.TMDBID, n)
		}
		got, err := svc.Get(ctx, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.LastCheckedAt == nil {
			t.Fatalf("WATCHING %d: last_checked_at nil after the 1st cycle", it.TMDBID)
		}
	}
	for _, it := range waiting {
		if n := cat.calls[wlKey(tr, it.TMDBID)]; n != 0 {
			t.Fatalf("WAITING %d: queries after the 1st cycle = %d, want 0", it.TMDBID, n)
		}
	}

	// 2nd cycle: the WATCHING ones went to the back of the queue and the 10 WAITING get their
	// turn.
	w.Sweep(ctx)
	for _, it := range waiting {
		if n := cat.calls[wlKey(tr, it.TMDBID)]; n != 1 {
			t.Errorf("WAITING %d: queries after the 2nd cycle = %d, want 1", it.TMDBID, n)
		}
	}

	// Monitored GRABBED: advances last_checked_at preserving the download's last_result and
	// last_detail.
	grabbed, _, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(100), Title: "Downloaded Movie", Year: 2026, WatchReleases: true,
	}, userID)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	wantDetail := "downloaded from Tracker A: Movie.2026.1080p.WEB-DL-GRP"
	if ok, err := svc.MarkGrabbed(ctx, grabbed.ID, wishlist.Grab{
		TrackerID: tr, ReleaseID: "r1", ReleaseName: "Movie.2026.1080p.WEB-DL-GRP",
		SizeBytes: 5 << 30, Detail: wantDetail,
	}); err != nil || !ok {
		t.Fatalf("MarkGrabbed: ok=%v err=%v", ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE wishlist_items SET last_checked_at = now() - interval '2 hours' WHERE id = $1`, grabbed.ID); err != nil {
		t.Fatalf("moving last_checked_at back: %v", err)
	}
	before, err := svc.Get(ctx, grabbed.ID)
	if err != nil {
		t.Fatalf("Get before: %v", err)
	}
	w.Sweep(ctx)
	after, err := svc.Get(ctx, grabbed.ID)
	if err != nil {
		t.Fatalf("Get after: %v", err)
	}
	if after.LastCheckedAt == nil || !after.LastCheckedAt.After(*before.LastCheckedAt) {
		t.Errorf("monitored GRABBED did not advance last_checked_at: %v -> %v", before.LastCheckedAt, after.LastCheckedAt)
	}
	if after.LastResult == nil || *after.LastResult != wishlist.ResultGrabbed ||
		after.LastDetail == nil || *after.LastDetail != wantDetail {
		t.Errorf("monitored GRABBED lost the download outcome: %v / %v", after.LastResult, after.LastDetail)
	}
}

// Scenario 2: waiting item with the notice on and a new matching release: ONE download
// announcement, NONE of a new release (order download → announce).
func TestWorkerWaitingWatchedGrabsWithoutDoubleNotice(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	torrentID := wlTorrent(t, pool)
	it, _, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(1), Title: "Waiting Movie", Year: 2026, WatchReleases: true,
	}, userID)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}}
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, add, ann, nil)

	// The 1st check with an empty catalog settles the baseline.
	w.CheckItem(ctx, it.ID)
	if len(ann.grabs) != 0 || len(ann.news) != 0 {
		t.Fatalf("1st check: grabs=%+v news=%+v, want empty", ann.grabs, ann.news)
	}

	// 2nd check: a new matching release shows up.
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	w.CheckItem(ctx, it.ID)

	if len(ann.grabs) != 1 || ann.grabs[0].r.ID != "r1" {
		t.Errorf("grabs = %+v, want ONE download announcement (r1)", ann.grabs)
	}
	if len(ann.news) != 0 || len(ann.summaries) != 0 {
		t.Errorf("news=%+v summaries=%+v, the same release must not produce a news notice", ann.news, ann.summaries)
	}
	seen, err := svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	if len(seen) != 1 || seen[0].ReleaseID != "r1" || seen[0].NotifiedAt == nil {
		t.Errorf("seen = %+v, want r1 stored with notified_at", seen)
	}
}

// Scenario 3: a rate limit while fetching the .torrent takes the tracker out of the rest of
// the cycle; the item does not try other releases of it, and the following items neither query
// it nor advance last_checked_at (nor get an error).
func TestWorkerRateLimitOnFetchDropsTrackerFromCycle(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	wlIsolateQueue(t, pool)
	tr := wlTracker(t, pool, userID)

	a := wlAdd(t, svc, userID, tmdb(1), nil)
	b := wlAdd(t, svc, userID, tmdb(2), nil)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, a.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.720p.WEB-DL-GRP", 3, a.TMDBID, 2026),
		wlRel(tr, "r2", "Movie.2026.1080p.WEB-DL-GRP", 5, a.TMDBID, 2026),
	}
	cat.rels[wlKey(tr, b.TMDBID)] = []wishlist.Release{
		wlRel(tr, "b1", "Movie.2026.1080p.WEB-DL-GRP", 4, b.TMDBID, 2026),
	}
	cat.fetchErr[tr+"/r1"] = fmt.Errorf("downloading .torrent: %w", unit3d.ErrRateLimited)

	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK}}
	wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil).Sweep(ctx)

	if len(cat.fetched) != 1 || cat.fetched[0] != tr+"/r1" {
		t.Errorf("fetched = %v, want to stop at the 1st 429 without trying r2 of the same tracker", cat.fetched)
	}
	if n := cat.calls[wlKey(tr, b.TMDBID)]; n != 0 {
		t.Errorf("queries on the 2nd item = %d, want 0 (tracker left the cycle)", n)
	}
	resA, _ := wlOutcome(t, svc, a.ID)
	if resA != wishlist.ResultError {
		t.Errorf("1st item last_result = %q, want error", resA)
	}
	gotB, err := svc.Get(ctx, b.ID)
	if err != nil {
		t.Fatalf("Get b: %v", err)
	}
	if gotB.LastCheckedAt != nil || gotB.LastResult != nil || gotB.LastDetail != nil {
		t.Errorf("2nd item was not queried yet changed: checked=%v result=%v detail=%v",
			gotB.LastCheckedAt, gotB.LastResult, gotB.LastDetail)
	}
}

// Scenario 4: an invalid .torrent on the first release tries the second and downloads (without
// calling Adder on the invalid one); a Cluster failure on the first does NOT try the second
// and marks error.
func TestWorkerReleaseFailureVsClusterFailure(t *testing.T) {
	t.Run("invalid torrent tries the next and downloads", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		tr := wlTracker(t, pool, userID)
		it := wlAdd(t, svc, userID, tmdb(1), nil)
		torrentID := wlTorrent(t, pool)

		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, "r1", "Movie.2026.720p.WEB-DL-GRP", 3, it.TMDBID, 2026),
			wlRel(tr, "r2", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		}
		cat.fetchData[tr+"/r1"] = []byte("<html>error page</html>")

		add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}}
		ann := &wlAnnouncer{}
		wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

		if len(cat.fetched) != 2 || cat.fetched[0] != tr+"/r1" || cat.fetched[1] != tr+"/r2" {
			t.Errorf("fetched = %v, want to try r1 (invalid) and then r2", cat.fetched)
		}
		if add.calls != 1 {
			t.Errorf("add.calls = %d, want 1 (Adder must not be called for an invalid .torrent)", add.calls)
		}
		got, err := svc.Get(ctx, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status != wishlist.StatusGrabbed || got.GrabbedReleaseID == nil || *got.GrabbedReleaseID != "r2" {
			t.Errorf("item = %+v, want GRABBED with r2", got)
		}
		if len(ann.grabs) != 1 || ann.grabs[0].r.ID != "r2" {
			t.Errorf("grabs = %+v, want r2", ann.grabs)
		}
	})

	t.Run("a Cluster failure does not try the next", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		tr := wlTracker(t, pool, userID)

		cases := []struct {
			name   string
			add    *wlAdder
			want   string
			reason string
		}{
			{
				"no eligible node",
				&wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddClusterFailed,
					Reason: wishlist.CheckNoEligibleNode, Nodes: []string{"node-01"}, Detail: "no eligible Node"}},
				"no eligible Node",
				wishlist.CheckNoEligibleNode,
			},
			{
				"no space",
				&wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddClusterFailed,
					Reason: wishlist.CheckNoNodeWithSpace, Detail: "no Node with disk space for the torrent"}},
				"no Node with disk space for the torrent",
				wishlist.CheckNoNodeWithSpace,
			},
			{
				"unexpected adapter error",
				&wlAdder{err: errors.New("database is down")},
				"database is down",
				wishlist.CheckAddFailed,
			},
		}
		for i, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				it := wlAdd(t, svc, userID, tmdb(i+1), nil)
				cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
				cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
					wlRel(tr, "r1", "Movie.2026.720p.WEB-DL-GRP", 3, it.TMDBID, 2026),
					wlRel(tr, "r2", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
				}
				ann := &wlAnnouncer{}
				wlNewWorker(svc, cat, c.add, ann, nil).CheckItem(ctx, it.ID)

				got, err := svc.Get(ctx, it.ID)
				if err != nil {
					t.Fatalf("Get: %v", err)
				}
				if got.Status != wishlist.StatusWaiting || got.GrabbedAt != nil {
					t.Errorf("item = %+v, want it to stay WAITING without a download", got)
				}
				result, detail := wlOutcome(t, svc, it.ID)
				if result != wishlist.ResultError || !strings.Contains(detail, c.want) {
					t.Errorf("outcome = %q/%q, want error containing %q", result, detail, c.want)
				}
				if reason, _ := wlReason(t, svc, it.ID); reason != c.reason {
					t.Errorf("last_reason = %q, want %q", reason, c.reason)
				}
				if c.add.calls != 1 || len(cat.fetched) != 1 {
					t.Errorf("add.calls=%d fetched=%v, a Cluster failure does not try another release", c.add.calls, cat.fetched)
				}
				if len(ann.grabs) != 0 {
					t.Errorf("grabs = %+v, want none", ann.grabs)
				}
			})
		}
	})
}

// Scenario 5: item cancelled between the choice and the addition — the reread right before the
// Adder sees it is no longer WAITING and stops without calling Adder.
func TestWorkerCancelledBeforeAddingSkipsAdder(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	cat.onFetch = func(wishlist.TrackerRef, wishlist.Release) {
		status := wishlist.StatusCancelled
		if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &status}); err != nil {
			t.Errorf("cancelling during FetchTorrent: %v", err)
		}
	}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: wlTorrent(t, pool)}}
	ann := &wlAnnouncer{}
	wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

	if add.calls != 0 {
		t.Errorf("add.calls = %d, want 0 (item cancelled before the Adder)", add.calls)
	}
	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusCancelled || got.GrabbedAt != nil || got.TorrentID != nil {
		t.Errorf("item = %+v, want it to stay CANCELLED", got)
	}
	if len(ann.grabs) != 0 || len(ann.orphaned) != 0 {
		t.Errorf("grabs=%+v orphaned=%+v, want no announcement", ann.grabs, ann.orphaned)
	}
}

// Scenario 6: AddOK followed by a false MarkGrabbed (item cancelled between the reread and the
// write): announces Orphaned for the operator to decide and does NOT announce Grabbed.
func TestWorkerAddOKWithMarkGrabbedFalseAnnouncesOrphaned(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	torrentID := wlTorrent(t, pool)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	add := &wlAdder{
		result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID},
		before: func() {
			status := wishlist.StatusCancelled
			if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &status}); err != nil {
				t.Errorf("cancelling in the middle of AddFile: %v", err)
			}
		},
	}
	ann := &wlAnnouncer{}
	wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusCancelled || got.GrabbedAt != nil || got.TorrentID != nil {
		t.Errorf("item = %+v, want it to stay CANCELLED without a recorded download", got)
	}
	if len(ann.grabs) != 0 {
		t.Errorf("grabs = %+v, must not announce a download", ann.grabs)
	}
	if len(ann.orphaned) != 1 || ann.orphaned[0].r.ID != "r1" ||
		ann.orphaned[0].trackerName != "Tracker A" || ann.orphaned[0].torrentID != torrentID {
		t.Errorf("orphaned = %+v, want ONE orphan notice for r1 / %s", ann.orphaned, torrentID)
	}
}

// Scenario 7: AddAlreadyHave with and without TorrentID marks the item as downloaded (with
// torrent_id or NULL), fixed sentence with the release name, without announcing a download;
// with the notice on, records the release as seen and does not announce it later.
func TestWorkerAddAlreadyHaveWithAndWithoutTorrentID(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	existing := wlTorrent(t, pool)

	cases := []struct {
		name      string
		torrentID string
		idx       int
	}{
		{"with torrent_id", existing, 1},
		{"without torrent_id (NULL)", "", 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			it, _, err := svc.Add(ctx, wishlist.AddInput{
				TMDBID: tmdb(c.idx), Title: "Duplicate Movie", Year: 2026, WatchReleases: true,
			}, userID)
			if err != nil {
				t.Fatalf("Add: %v", err)
			}
			cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
			add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddAlreadyHave, TorrentID: c.torrentID}}
			ann := &wlAnnouncer{}
			w := wlNewWorker(svc, cat, add, ann, nil)

			// Settles the baseline with an empty catalog.
			w.CheckItem(ctx, it.ID)

			// The release the Cluster already had shows up.
			rel := wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)
			cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{rel}
			w.CheckItem(ctx, it.ID)

			got, err := svc.Get(ctx, it.ID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.Status != wishlist.StatusGrabbed {
				t.Errorf("status = %q, want GRABBED", got.Status)
			}
			if c.torrentID == "" {
				if got.TorrentID != nil {
					t.Errorf("torrent_id = %v, want nil when TorrentID is empty", got.TorrentID)
				}
			} else if got.TorrentID == nil || *got.TorrentID != c.torrentID {
				t.Errorf("torrent_id = %v, want %s", got.TorrentID, c.torrentID)
			}
			wlWantReason(t, svc, it.ID, wishlist.CheckAlreadyInCluster, `{"release":"`+rel.Name+`"}`)
			wantDetail := fmt.Sprintf("the Cluster already had this release (%s)", rel.Name)
			if got.LastDetail == nil || *got.LastDetail != wantDetail {
				t.Errorf("last_detail = %v, want %q", got.LastDetail, wantDetail)
			}
			if len(ann.grabs) != 0 {
				t.Errorf("grabs = %+v, AddAlreadyHave does not notify a download", ann.grabs)
			}
			if len(ann.news) != 0 {
				t.Errorf("news = %+v, AddAlreadyHave must not produce a news notice", ann.news)
			}
			seen, err := svc.Seen(ctx, it.ID)
			if err != nil {
				t.Fatalf("Seen: %v", err)
			}
			if len(seen) != 1 || seen[0].ReleaseID != "r1" || seen[0].NotifiedAt == nil {
				t.Errorf("seen = %+v, want r1 recorded as notified", seen)
			}

			// Next check as a monitored GRABBED: the release does not come back as new.
			w.CheckItem(ctx, it.ID)
			if len(ann.news) != 0 {
				t.Errorf("news after the 2nd check = %+v, want empty", ann.news)
			}
		})
	}
}

// Scenario 8: a new release with 0 seeders (criteria ask 1) does not announce and is NOT
// stored as seen; in the next cycle, with 1 seeder, it matches and announces.
func TestWorkerRefusedForSeedersNotSeenAndReevaluated(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	cr := wishlist.Criteria{MinSeeders: 1}
	it, _, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(1), Title: "Seeders Movie", Year: 2026, Criteria: &cr, WatchOnly: true,
	}, userID)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)

	// 1st cycle: settles an empty baseline.
	w.CheckItem(ctx, it.ID)

	// 2nd cycle: new release with 0 seeders.
	rel := wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)
	rel.Seeders = 0
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{rel}
	w.CheckItem(ctx, it.ID)

	if len(ann.news) != 0 {
		t.Errorf("news = %+v, a release with 0 seeders must not announce", ann.news)
	}
	seen, err := svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	if len(seen) != 0 {
		t.Errorf("seen = %+v, a refused release must NOT enter wishlist_releases", seen)
	}

	// 3rd cycle: the release gets 1 seeder → matches and announces.
	rel.Seeders = 1
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{rel}
	w.CheckItem(ctx, it.ID)

	if len(ann.news) != 1 || ann.news[0].r.ID != "r1" {
		t.Errorf("news = %+v, want 1 notice when it reached 1 seeder", ann.news)
	}
	seen, err = svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	if len(seen) != 1 || seen[0].ReleaseID != "r1" || seen[0].NotifiedAt == nil {
		t.Errorf("seen = %+v, want r1 stored after the notice", seen)
	}
}

// Scenario 9: an incomplete listing stores what came without announcing and does NOT settle
// the baseline; the next cycle with a complete listing settles it without announcing; the
// third, with a new release, announces.
func TestWorkerPartialListingSettlesNoBaseline(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlMonitored(t, svc, userID, tmdb(1))
	k := wlKey(tr, it.TMDBID)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)

	r1 := wlRel(tr, "r1", "Movie.2026.720p.WEB-DL-GRP", 3, it.TMDBID, 2026)
	r2 := wlRel(tr, "r2", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)
	r3 := wlRel(tr, "r3", "Movie.2026.2160p.WEB-DL-GRP", 15, it.TMDBID, 2026)

	// 1st cycle: incomplete listing.
	cat.incomplete[k] = true
	cat.rels[k] = []wishlist.Release{r1}
	w.CheckItem(ctx, it.ID)

	baselines, err := svc.Baselined(ctx, it.ID)
	if err != nil {
		t.Fatalf("Baselined: %v", err)
	}
	if baselines[tr] {
		t.Error("an incomplete listing must not settle the baseline")
	}
	if len(ann.news) != 0 {
		t.Errorf("news on the 1st cycle = %+v, want empty", ann.news)
	}
	seen, err := svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	if len(seen) != 1 || seen[0].ReleaseID != "r1" || seen[0].NotifiedAt != nil {
		t.Errorf("seen on the 1st cycle = %+v, want r1 recorded without a notice", seen)
	}

	// 2nd cycle: a complete listing settles the baseline silently (not even r2 announces).
	cat.incomplete[k] = false
	cat.rels[k] = []wishlist.Release{r1, r2}
	w.CheckItem(ctx, it.ID)

	baselines, err = svc.Baselined(ctx, it.ID)
	if err != nil {
		t.Fatalf("Baselined: %v", err)
	}
	if !baselines[tr] {
		t.Error("a complete listing must settle the baseline")
	}
	if len(ann.news) != 0 {
		t.Errorf("news on the 2nd cycle = %+v, want empty (baseline just settled)", ann.news)
	}

	// 3rd cycle: a new release announces.
	cat.rels[k] = []wishlist.Release{r1, r2, r3}
	w.CheckItem(ctx, it.ID)
	if len(ann.news) != 1 || ann.news[0].r.ID != "r3" {
		t.Errorf("news on the 3rd cycle = %+v, want only r3", ann.news)
	}
}

// Scenario 10: turning the notice off and on deletes history/baselines and rebuilds the
// baseline silently — releases that showed up in between do NOT announce.
func TestWorkerNoticeOffAndOnRebuildsBaseline(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	// Criteria 2160p on WAITING so the 1080p ones are not downloaded, or GRABBED with the
	// notice on.
	it, _, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(1), Title: "Turned On Again Movie", Year: 2026, WatchReleases: true,
	}, userID)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if ok, err := svc.MarkGrabbed(ctx, it.ID, wishlist.Grab{
		TrackerID: tr, ReleaseID: "r0", ReleaseName: "Movie.2026.720p.WEB-DL-GRP",
		SizeBytes: 2 << 30, Detail: "downloaded from Tracker A: Movie.2026.720p.WEB-DL-GRP",
	}); err != nil || !ok {
		t.Fatalf("MarkGrabbed: ok=%v err=%v", ok, err)
	}

	k := wlKey(tr, it.TMDBID)
	r1 := wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)
	r2 := wlRel(tr, "r2", "Movie.2026.2160p.WEB-DL-GRP", 15, it.TMDBID, 2026)
	r3 := wlRel(tr, "r3", "Movie.2026.2160p.Remux-GRP", 40, it.TMDBID, 2026)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[k] = []wishlist.Release{r1}
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)

	// Settles the initial baseline with r1.
	w.CheckItem(ctx, it.ID)

	// Turns the notice off; r2 shows up while it is off.
	off := false
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{WatchReleases: &off}); err != nil {
		t.Fatalf("turning the notice off: %v", err)
	}
	cat.rels[k] = []wishlist.Release{r1, r2}

	// Turns the notice on again: history and baseline are reset.
	on := true
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{WatchReleases: &on}); err != nil {
		t.Fatalf("turning the notice on again: %v", err)
	}
	w.CheckItem(ctx, it.ID)
	if len(ann.news) != 0 {
		t.Errorf("news after turning on = %+v, releases from in between must not announce", ann.news)
	}

	// Next cycle: only r3 (which showed up after the new baseline) announces.
	cat.rels[k] = []wishlist.Release{r1, r2, r3}
	w.CheckItem(ctx, it.ID)
	if len(ann.news) != 1 || ann.news[0].r.ID != "r3" {
		t.Errorf("news after the new baseline = %+v, want only r3", ann.news)
	}
}

// Scenario 11: 6 new ones → one NewReleasesSummary and no individual one; 5 new → five
// individual NewRelease and no summary. All stored as notified so they do not repeat.
func TestWorkerNoticeCapFiveVsSix(t *testing.T) {
	t.Run("6 new produce one summary and no individual notice", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		trA := wlTracker(t, pool, userID)
		trB := wlTracker(t, pool, userID)
		it := wlMonitored(t, svc, userID, tmdb(1))
		cat := newWlCatalog(wishlist.TrackerRef{ID: trA, Name: "Tracker A"}, wishlist.TrackerRef{ID: trB, Name: "Tracker B"})
		ann := &wlAnnouncer{}
		w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)
		w.CheckItem(ctx, it.ID) // settles an empty baseline on both trackers

		for i := 1; i <= 4; i++ {
			id := fmt.Sprintf("a%d", i)
			cat.rels[wlKey(trA, it.TMDBID)] = append(cat.rels[wlKey(trA, it.TMDBID)],
				wlRel(trA, id, "Movie.2026.1080p.WEB-DL-GRP"+id, int64(i), it.TMDBID, 2026))
		}
		for i := 1; i <= 2; i++ {
			id := fmt.Sprintf("b%d", i)
			cat.rels[wlKey(trB, it.TMDBID)] = append(cat.rels[wlKey(trB, it.TMDBID)],
				wlRel(trB, id, "Movie.2026.1080p.WEB-DL-GRP"+id, int64(i), it.TMDBID, 2026))
		}
		w.CheckItem(ctx, it.ID)

		if len(ann.news) != 0 {
			t.Errorf("news = %+v, above the cap no individual notice goes out", ann.news)
		}
		if len(ann.summaries) != 1 {
			t.Fatalf("summaries = %+v, want exactly 1 summary", ann.summaries)
		}
		if ann.summaries[0].count != 6 || !reflect.DeepEqual(ann.summaries[0].trackerNames, []string{"Tracker A", "Tracker B"}) {
			t.Errorf("summary = %+v, want count=6 and trackers=[Tracker A, Tracker B]", ann.summaries[0])
		}
		seen, err := svc.Seen(ctx, it.ID)
		if err != nil {
			t.Fatalf("Seen: %v", err)
		}
		if len(seen) != 6 {
			t.Errorf("seen = %d, want 6", len(seen))
		}
		for _, s := range seen {
			if s.NotifiedAt == nil {
				t.Errorf("release %s without notified_at", s.ReleaseID)
			}
		}
		w.CheckItem(ctx, it.ID)
		if len(ann.summaries) != 1 || len(ann.news) != 0 {
			t.Errorf("the summary must not repeat: summaries=%d news=%d", len(ann.summaries), len(ann.news))
		}
	})

	t.Run("5 new produce five individual notices and no summary", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		tr := wlTracker(t, pool, userID)
		it := wlMonitored(t, svc, userID, tmdb(1))
		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		ann := &wlAnnouncer{}
		w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)
		w.CheckItem(ctx, it.ID) // settles an empty baseline

		for i := 1; i <= 5; i++ {
			id := fmt.Sprintf("r%d", i)
			cat.rels[wlKey(tr, it.TMDBID)] = append(cat.rels[wlKey(tr, it.TMDBID)],
				wlRel(tr, id, "Movie.2026.1080p.WEB-DL-GRP"+id, int64(i), it.TMDBID, 2026))
		}
		w.CheckItem(ctx, it.ID)

		if len(ann.news) != 5 {
			t.Errorf("news = %d, want 5 individual", len(ann.news))
		}
		if len(ann.summaries) != 0 {
			t.Errorf("summaries = %+v, want no summary at the exact cap of 5", ann.summaries)
		}
		w.CheckItem(ctx, it.ID)
		if len(ann.news) != 5 {
			t.Errorf("news repeated on the next check: %d", len(ann.news))
		}
	})
}

// Scenario 12: failure writing the seen ones (RecordSeen fails in the database or context
// cancelled): NO announcement goes out (not even a partial one).
func TestWorkerFailedSeenWriteDoesNotAnnounce(t *testing.T) {
	t.Run("a database error in RecordSeen blocks the whole batch", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		tr := wlTracker(t, pool, userID)
		it := wlMonitored(t, svc, userID, tmdb(1))
		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		ann := &wlAnnouncer{}
		w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)
		w.CheckItem(ctx, it.ID) // settles an empty baseline

		// The 2nd release carries a NUL byte (\x00), refused by Postgres TEXT on RecordSeen's
		// INSERT — Seen and Baselined pass, and the whole batch fails on the write.
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
			wlRel(tr, "r2", "Movie.2026.2160p.WEB-DL-GRP\x00", 15, it.TMDBID, 2026),
		}
		w.CheckItem(ctx, it.ID)

		if len(ann.news) != 0 || len(ann.summaries) != 0 {
			t.Errorf("news=%+v summaries=%+v, a failed write of the seen ones must not announce any release", ann.news, ann.summaries)
		}
		seen, err := svc.Seen(ctx, it.ID)
		if err != nil {
			t.Fatalf("Seen: %v", err)
		}
		if len(seen) != 0 {
			t.Errorf("seen = %+v, want empty after the write error", seen)
		}
	})

	t.Run("a cancelled context prevents announcements", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		tr := wlTracker(t, pool, userID)
		it := wlMonitored(t, svc, userID, tmdb(1))
		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		ann := &wlAnnouncer{}
		w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)
		w.CheckItem(context.Background(), it.ID) // settles a baseline

		ctx, cancel := context.WithCancel(context.Background())
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		}
		cat.onReleases = func(wishlist.TrackerRef, int) { cancel() }
		w.CheckItem(ctx, it.ID)

		if len(ann.news) != 0 || len(ann.summaries) != 0 {
			t.Errorf("news=%+v summaries=%+v, want no announcement with a cancelled context", ann.news, ann.summaries)
		}
	})
}

// Scenario 13: MovieCategoryIDs with an error counts the tracker as failed and its releases
// are NOT used (it is not treated as "unknown profile").
func TestWorkerMovieCategoryErrorFailsTracker(t *testing.T) {
	t.Run("single tracker with an error in MovieCategoryIDs", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		tr := wlTracker(t, pool, userID)
		it := wlAdd(t, svc, userID, tmdb(1), nil)

		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		}
		cat.catErr[tr] = errors.New("failed to read profile")
		add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK}}
		wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil).CheckItem(ctx, it.ID)

		if add.calls != 0 {
			t.Errorf("add.calls = %d, releases of a tracker with an error in MovieCategoryIDs must not be used", add.calls)
		}
		res, detail := wlOutcome(t, svc, it.ID)
		if res != wishlist.ResultError || !strings.Contains(detail, "Tracker A") {
			t.Errorf("outcome = %q/%q, want an error pointing to Tracker A", res, detail)
		}
	})

	t.Run("partial failure in MovieCategoryIDs drops only the failed tracker", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		trA := wlTracker(t, pool, userID)
		trB := wlTracker(t, pool, userID)
		it := wlAdd(t, svc, userID, tmdb(1), nil)

		cat := newWlCatalog(wishlist.TrackerRef{ID: trA, Name: "Failed"}, wishlist.TrackerRef{ID: trB, Name: "Healthy"})
		cat.rels[wlKey(trA, it.TMDBID)] = []wishlist.Release{
			wlRel(trA, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		}
		cat.catErr[trA] = errors.New("profile unavailable")
		add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK}}
		wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil).CheckItem(ctx, it.ID)

		if add.calls != 0 {
			t.Errorf("add.calls = %d, want 0 (a release of the failed tracker must not be used)", add.calls)
		}
		res, detail := wlOutcome(t, svc, it.ID)
		if res != wishlist.ResultNoRelease || !strings.HasSuffix(detail, " (no answer from: Failed)") {
			t.Errorf("outcome = %q/%q, want no_release with (no answer from: Failed)", res, detail)
		}
	})
}

// Scenario 14: criteria.tracker_ids without any active tracker → error with the exact
// sentence, not no_release.
func TestWorkerTrackerIDsWithoutActiveTracker(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	trActive := wlTracker(t, pool, userID)
	trInactive := wlTracker(t, pool, userID)
	c := wishlist.Criteria{TrackerIDs: []string{trInactive}}
	it := wlAdd(t, svc, userID, tmdb(1), &c)

	cat := newWlCatalog(wishlist.TrackerRef{ID: trActive, Name: "Active"})
	wlNewWorker(svc, cat, &wlAdder{}, &wlAnnouncer{}, nil).CheckItem(ctx, it.ID)

	res, detail := wlOutcome(t, svc, it.ID)
	if res != wishlist.ResultError {
		t.Errorf("last_result = %q, want error", res)
	}
	if want := "none of the trackers chosen for this movie is active"; detail != want {
		t.Errorf("last_detail = %q, want %q", detail, want)
	}
	wlWantReason(t, svc, it.ID, wishlist.CheckTrackersInactive, `{}`)
}

// Scenario 15: another version in the Cluster → no_match with the detail; in the next cycle
// the Adder is NOT called again for the same release; if another release shows up, the new one
// is tried.
func TestWorkerOtherVersionSkipsSameReleaseAndTriesNew(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	torrentID := wlTorrent(t, pool)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	r1 := wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)
	r2 := wlRel(tr, "r2", "Movie.2026.2160p.WEB-DL-GRP", 15, it.TMDBID, 2026)
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{r1}

	otherDetail := `the Cluster already has another version of this movie («Movie.2026.720p.x265»)`
	add := &wlAdder{
		result: wishlist.AddResult{Outcome: wishlist.AddOtherVersion, Detail: otherDetail,
			Versions: []string{"Movie.2026.720p.x265"}},
	}
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, add, ann, nil)

	// 1st cycle: r1 is refused because of another version.
	w.CheckItem(ctx, it.ID)
	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusWaiting || got.GrabbedAt != nil {
		t.Errorf("item = %+v, want it to stay WAITING", got)
	}
	res, detail := wlOutcome(t, svc, it.ID)
	if res != wishlist.ResultNoMatch || detail != otherDetail {
		t.Errorf("outcome = %q/%q, want no_match/%q", res, detail, otherDetail)
	}
	if add.calls != 1 || len(cat.fetched) != 1 || len(ann.grabs) != 0 {
		t.Errorf("1st cycle: add.calls=%d fetched=%v grabs=%+v", add.calls, cat.fetched, ann.grabs)
	}

	wlWantReason(t, svc, it.ID, wishlist.CheckOtherVersion, `{"versions":["Movie.2026.720p.x265"]}`)

	// 2nd cycle with the same list [r1]: does NOT call FetchTorrent nor Adder again.
	w.CheckItem(ctx, it.ID)
	if add.calls != 1 || len(cat.fetched) != 1 {
		t.Errorf("2nd cycle: add.calls=%d fetched=%v, must not try r1 again", add.calls, cat.fetched)
	}
	res, detail = wlOutcome(t, svc, it.ID)
	if res != wishlist.ResultNoMatch || detail != otherDetail {
		t.Errorf("2nd cycle outcome = %q/%q, want to keep no_match/%q", res, detail, otherDetail)
	}

	// 3rd cycle: r2 shows up → skips r1 and tries r2 normally.
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{r1, r2}
	add.mu.Lock()
	add.result = wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}
	add.mu.Unlock()
	w.CheckItem(ctx, it.ID)

	if add.calls != 2 || len(cat.fetched) != 2 || cat.fetched[1] != tr+"/r2" {
		t.Errorf("3rd cycle: add.calls=%d fetched=%v, want to try r2", add.calls, cat.fetched)
	}
	got, err = svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get on the 3rd cycle: %v", err)
	}
	if got.Status != wishlist.StatusGrabbed || got.GrabbedReleaseID == nil || *got.GrabbedReleaseID != "r2" {
		t.Errorf("3rd cycle item = %+v, want GRABBED with r2", got)
	}
}

// Scenario 16: two simultaneous checks of the same item (CheckItem in two goroutines, with the
// Catalog blocking): only one queries the tracker.
func TestWorkerConcurrentCheckItemLocksInMemory(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	torrentID := wlTorrent(t, pool)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	cat.onReleases = func(wishlist.TrackerRef, int) {
		once.Do(func() { close(entered) })
		<-release
	}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}}
	w := wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.CheckItem(ctx, it.ID)
	}()

	<-entered
	// The 2nd goroutine tries to check the SAME item while the 1st is blocked on the tracker:
	// it returns at once without querying the tracker.
	done2 := make(chan struct{})
	go func() {
		w.CheckItem(ctx, it.ID)
		close(done2)
	}()
	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("the 2nd CheckItem blocked; it should skip at once because of the in-memory lock")
	}

	close(release)
	wg.Wait()

	if n := cat.calls[wlKey(tr, it.TMDBID)]; n != 1 {
		t.Errorf("queries to the tracker = %d, want 1", n)
	}
	if add.calls != 1 {
		t.Errorf("add.calls = %d, want 1", add.calls)
	}
}

// Scenario 17: the DownloadLink (with passkey=SECRET) reaches FetchTorrent, but NEVER shows up
// in last_detail, last_params, wishlist_releases or any Announcer argument (Grabbed,
// NewRelease, NewReleasesSummary, Orphaned).
func TestWorkerDownloadLinkDoesNotLeak(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	secretLink := "https://tracker.example/torrent/download/1.abc?passkey=SECRET" // nolint:gosec // G101: fake test passkey

	// 1) Grabbed flow (with WatchReleases so it also writes to wishlist_releases).
	itGrab, _, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(1), Title: "Grab Movie", Year: 2026, WatchReleases: true,
	}, userID)
	if err != nil {
		t.Fatalf("Add grab: %v", err)
	}
	relGrab := wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, itGrab.TMDBID, 2026)
	relGrab.DownloadLink = secretLink

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, itGrab.TMDBID)] = []wishlist.Release{relGrab}
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: wlTorrent(t, pool)}}, ann, nil)
	w.CheckItem(ctx, itGrab.ID)

	if len(cat.fetchedRels) != 1 || cat.fetchedRels[0].DownloadLink != secretLink {
		t.Fatalf("FetchTorrent did not receive DownloadLink: %+v", cat.fetchedRels)
	}
	_, detail := wlOutcome(t, svc, itGrab.ID)
	wlNoSecret(t, detail)
	seen, err := svc.Seen(ctx, itGrab.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	wlNoSecret(t, fmt.Sprintf("%+v", seen))
	if len(ann.grabs) != 1 || ann.grabs[0].r.DownloadLink != "" {
		t.Fatalf("Grabbed received DownloadLink: %+v", ann.grabs)
	}
	wlNoSecret(t, fmt.Sprintf("%+v", ann.grabs[0]))

	// 2) NewRelease flow (monitored item).
	itWatch := wlMonitored(t, svc, userID, tmdb(2))
	w.CheckItem(ctx, itWatch.ID) // settles an empty baseline
	relNew := wlRel(tr, "r2", "Movie.2026.2160p.WEB-DL-GRP", 12, itWatch.TMDBID, 2026)
	relNew.DownloadLink = secretLink
	cat.rels[wlKey(tr, itWatch.TMDBID)] = []wishlist.Release{relNew}
	w.CheckItem(ctx, itWatch.ID)

	if len(ann.news) != 1 || ann.news[0].r.DownloadLink != "" {
		t.Fatalf("NewRelease received DownloadLink: %+v", ann.news)
	}
	wlNoSecret(t, fmt.Sprintf("%+v", ann.news[0]))
	seenWatch, err := svc.Seen(ctx, itWatch.ID)
	if err != nil {
		t.Fatalf("Seen watch: %v", err)
	}
	wlNoSecret(t, fmt.Sprintf("%+v", seenWatch))

	// 3) Orphaned flow (AddOK + false MarkGrabbed).
	itOrph := wlAdd(t, svc, userID, tmdb(3), nil)
	relOrph := wlRel(tr, "r3", "Movie.2026.1080p.WEB-DL-GRP", 6, itOrph.TMDBID, 2026)
	relOrph.DownloadLink = secretLink
	cat.rels[wlKey(tr, itOrph.TMDBID)] = []wishlist.Release{relOrph}
	addOrph := &wlAdder{
		result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: wlTorrent(t, pool)},
		before: func() {
			status := wishlist.StatusCancelled
			if _, err := svc.Update(ctx, itOrph.ID, wishlist.UpdateInput{Status: &status}); err != nil {
				t.Errorf("cancel: %v", err)
			}
		},
	}
	wlNewWorker(svc, cat, addOrph, ann, nil).CheckItem(ctx, itOrph.ID)

	if len(ann.orphaned) != 1 || ann.orphaned[0].r.DownloadLink != "" {
		t.Fatalf("Orphaned received DownloadLink: %+v", ann.orphaned)
	}
	wlNoSecret(t, fmt.Sprintf("%+v", ann.orphaned[0]))
}

// --- Scenarios F4d (fixes from the Wishlist Worker review) ---

// F4d-1: after AddOK, the record does not die if the caller's context is cancelled right after
// AddFile; and if MarkGrabbed still returns a database error, it announces Orphaned and not
// Grabbed.
func TestWorkerAddOKRecordsAfterAdding(t *testing.T) {
	t.Run("context cancelled after AddOK still records and announces Grabbed", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		tr := wlTracker(t, pool, userID)
		torrentID := wlTorrent(t, pool)
		it, _, err := svc.Add(context.Background(), wishlist.AddInput{
			TMDBID: tmdb(1), Title: "Movie Cancelled At The End", Year: 2026, WatchReleases: true,
		}, userID)
		if err != nil {
			t.Fatalf("Add: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		}
		add := &wlAdder{
			result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID},
			before: func() { cancel() },
		}
		ann := &wlAnnouncer{}
		wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

		got, err := svc.Get(context.Background(), it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status != wishlist.StatusGrabbed || got.TorrentID == nil || *got.TorrentID != torrentID {
			t.Errorf("item = %+v, want GRABBED pointing to %s even with the ctx cancelled", got, torrentID)
		}
		if len(ann.grabs) != 1 || ann.grabs[0].r.ID != "r1" || ann.grabs[0].torrentID != torrentID {
			t.Errorf("grabs = %+v, want ONE download announcement", ann.grabs)
		}
		if len(ann.orphaned) != 0 {
			t.Errorf("orphaned = %+v, want none", ann.orphaned)
		}
		seen, err := svc.Seen(context.Background(), it.ID)
		if err != nil {
			t.Fatalf("Seen: %v", err)
		}
		if len(seen) != 1 || seen[0].ReleaseID != "r1" || seen[0].NotifiedAt == nil {
			t.Errorf("seen = %+v, want r1 recorded as notified", seen)
		}
	})

	t.Run("an error in MarkGrabbed after AddOK announces Orphaned and not Grabbed", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		tr := wlTracker(t, pool, userID)
		it := wlAdd(t, svc, userID, tmdb(2), nil)

		// A UUID missing from the torrents table causes a real FK violation in MarkGrabbed.
		missingTorrent := "00000000-0000-0000-0000-000000000099"
		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		}
		add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: missingTorrent}}
		ann := &wlAnnouncer{}
		wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

		got, err := svc.Get(ctx, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status != wishlist.StatusWaiting || got.GrabbedAt != nil {
			t.Errorf("item = %+v, want it to stay WAITING after the MarkGrabbed error", got)
		}
		if len(ann.grabs) != 0 {
			t.Errorf("grabs = %+v, must not announce a download when MarkGrabbed fails", ann.grabs)
		}
		if len(ann.orphaned) != 1 || ann.orphaned[0].r.ID != "r1" ||
			ann.orphaned[0].trackerName != "Tracker A" || ann.orphaned[0].torrentID != missingTorrent {
			t.Errorf("orphaned = %+v, want ONE orphan notice for r1 / %s", ann.orphaned, missingTorrent)
		}
	})
}

// F4d-2: if MarkGrabbed works and RecordSeen fails, the Worker logs the error and still
// announces Grabbed and returns true (the download happened and the operator has to know).
func TestWorkerFailedRecordSeenAfterGrabStillAnnounces(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	trBom := wlTracker(t, pool, userID)
	torrentID := wlTorrent(t, pool)

	it, _, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(1), Title: "Failed RecordSeen Movie", Year: 2026, WatchReleases: true,
	}, userID)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	// Settles trBom's empty baseline before its new release comes in.
	cat := newWlCatalog(wishlist.TrackerRef{ID: trBom, Name: "Tracker B"})
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}}
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, add, ann, nil)
	w.CheckItem(ctx, it.ID)

	// Tracker without UUID: MarkGrabbed accepts NULLIF('', '')::uuid → NULL, while RecordSeen
	// fails on the u.tracker_id::uuid cast in Postgres.
	trNoID := wishlist.TrackerRef{ID: "", Name: "Tracker Without ID"}
	cat.trackers = []wishlist.TrackerRef{trNoID, {ID: trBom, Name: "Tracker B"}}
	cat.rels[wlKey(trNoID.ID, it.TMDBID)] = []wishlist.Release{
		wlRel(trNoID.ID, "r1", "Movie.2026.720p.WEB-DL-GRP", 3, it.TMDBID, 2026),
	}
	cat.rels[wlKey(trBom, it.TMDBID)] = []wishlist.Release{
		wlRel(trBom, "r2", "Movie.2026.2160p.WEB-DL-GRP", 15, it.TMDBID, 2026),
	}
	w.CheckItem(ctx, it.ID)

	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusGrabbed || got.GrabbedReleaseID == nil || *got.GrabbedReleaseID != "r1" ||
		got.TorrentID == nil || *got.TorrentID != torrentID {
		t.Errorf("item = %+v, want GRABBED with r1 / %s", got, torrentID)
	}
	if len(ann.grabs) != 1 || ann.grabs[0].r.ID != "r1" || ann.grabs[0].torrentID != torrentID {
		t.Errorf("grabs = %+v, a failed RecordSeen must not silence the download notice", ann.grabs)
	}
	if len(ann.orphaned) != 0 {
		t.Errorf("orphaned = %+v, want none", ann.orphaned)
	}
	// recordGrab returned true → the notices branch ran and announced the new release of the
	// other tracker.
	if len(ann.news) != 1 || ann.news[0].r.ID != "r2" {
		t.Errorf("news = %+v, want r2 announced (proves recordGrab returned true)", ann.news)
	}
	seen, err := svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	if len(seen) != 1 || seen[0].ReleaseID != "r2" {
		t.Errorf("seen = %+v, want only r2 (r1 failed in RecordSeen)", seen)
	}
}

// F4d-3: the other version memory expires after 24 h (trying again and remembering again if
// the Cluster refuses again), is invalidated when the item changes (updated_at changes) and
// has the expired entries of every item pruned at the start of Sweep.
func TestWorkerOtherVersionExpiryAndPruning(t *testing.T) {
	t.Run("refusal within validity skips and an expired one tries again", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		tr := wlTracker(t, pool, userID)
		it := wlAdd(t, svc, userID, tmdb(1), nil)
		torrentID := wlTorrent(t, pool)

		now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		r1 := wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026)
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{r1}

		add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOtherVersion, Detail: "another version in the Cluster"}}
		w := wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil)
		w.SetNowForTest(func() time.Time { return now })

		// 1st cycle: refuses and remembers at t0.
		w.CheckItem(ctx, it.ID)
		if add.calls != 1 {
			t.Fatalf("1st cycle: add.calls = %d, want 1", add.calls)
		}

		// 23 h later: still within validity → keeps skipping.
		now = now.Add(23 * time.Hour)
		w.CheckItem(ctx, it.ID)
		if add.calls != 1 {
			t.Fatalf("23 h later: add.calls = %d, want 1 (still within 24 h)", add.calls)
		}

		// 24 h later: expired → tries again; the Cluster refuses again → remembers at t0+24h.
		now = now.Add(1 * time.Hour)
		w.CheckItem(ctx, it.ID)
		if add.calls != 2 {
			t.Fatalf("24 h later: add.calls = %d, want 2 (an expired refusal is tried again)", add.calls)
		}

		// 12 h after the second refusal: within the new validity → skips.
		now = now.Add(12 * time.Hour)
		w.CheckItem(ctx, it.ID)
		if add.calls != 2 {
			t.Fatalf("12 h after remembering again: add.calls = %d, want 2", add.calls)
		}

		// 12 h more (24 h since the second refusal): the operator removed the other version →
		// downloads.
		now = now.Add(12 * time.Hour)
		add.mu.Lock()
		add.result = wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}
		add.mu.Unlock()
		w.CheckItem(ctx, it.ID)
		if add.calls != 3 {
			t.Fatalf("after the 2nd validity expires: add.calls = %d, want 3", add.calls)
		}
		got, err := svc.Get(ctx, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status != wishlist.StatusGrabbed || got.TorrentID == nil || *got.TorrentID != torrentID {
			t.Errorf("item = %+v, want GRABBED with %s", got, torrentID)
		}
	})

	t.Run("changing the item invalidates the refusal even within 24 h", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		tr := wlTracker(t, pool, userID)
		it := wlAdd(t, svc, userID, tmdb(2), nil)
		torrentID := wlTorrent(t, pool)

		now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		}
		add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOtherVersion, Detail: "another version"}}
		w := wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil)
		w.SetNowForTest(func() time.Time { return now })

		w.CheckItem(ctx, it.ID)
		if add.calls != 1 {
			t.Fatalf("1st cycle: add.calls = %d, want 1", add.calls)
		}

		// The operator cancels and reactivates (changes updated_at): the previous refusal no
		// longer holds.
		time.Sleep(5 * time.Millisecond)
		cancelled := wishlist.StatusCancelled
		if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &cancelled}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		waiting := wishlist.StatusWaiting
		if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &waiting}); err != nil {
			t.Fatalf("reativar: %v", err)
		}

		add.mu.Lock()
		add.result = wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}
		add.mu.Unlock()
		w.CheckItem(ctx, it.ID)
		if add.calls != 2 {
			t.Fatalf("after reactivating: add.calls = %d, want 2 (updated_at changed)", add.calls)
		}
		got, err := svc.Get(ctx, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status != wishlist.StatusGrabbed {
			t.Errorf("status = %q, want GRABBED", got.Status)
		}
	})

	t.Run("Sweep prunes expired entries of every item", func(t *testing.T) {
		svc, pool, userID, tmdb := wlSetup(t, "{}")
		ctx := context.Background()
		wlIsolateQueue(t, pool)
		tr := wlTracker(t, pool, userID)
		it := wlAdd(t, svc, userID, tmdb(3), nil)

		now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
		cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
		}
		add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOtherVersion, Detail: "another version"}}
		w := wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil)
		w.SetNowForTest(func() time.Time { return now })

		w.CheckItem(ctx, it.ID)
		if got := w.OtherVerCountForTest(); got != 1 {
			t.Fatalf("entries in memory = %d, want 1", got)
		}

		// Cancels the item so it no longer comes back in Due; Sweep still has to prune it once
		// it expires.
		cancelled := wishlist.StatusCancelled
		if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &cancelled}); err != nil {
			t.Fatalf("cancel: %v", err)
		}

		now = now.Add(23 * time.Hour)
		w.Sweep(ctx)
		if got := w.OtherVerCountForTest(); got != 1 {
			t.Fatalf("entries at 23 h = %d, want 1", got)
		}

		now = now.Add(1 * time.Hour)
		w.Sweep(ctx)
		if got := w.OtherVerCountForTest(); got != 0 {
			t.Errorf("entries after 24 h = %d, want 0 (pruned at the start of Sweep)", got)
		}
	})
}

// F4d-4: a rate limit in FetchTorrent is a tracker failure, not a release failure — it does
// not spend maxGrabAttempts (3). Three trackers limit in a row and the fourth, healthy,
// downloads.
func TestWorkerRateLimitSpendsNoAttempt(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	torrentID := wlTorrent(t, pool)

	tr1 := wlTracker(t, pool, userID)
	tr2 := wlTracker(t, pool, userID)
	tr3 := wlTracker(t, pool, userID)
	tr4 := wlTracker(t, pool, userID)
	cat := newWlCatalog(
		wishlist.TrackerRef{ID: tr1, Name: "Limited 1"},
		wishlist.TrackerRef{ID: tr2, Name: "Limited 2"},
		wishlist.TrackerRef{ID: tr3, Name: "Limited 3"},
		wishlist.TrackerRef{ID: tr4, Name: "Healthy 4"},
	)
	cat.rels[wlKey(tr1, it.TMDBID)] = []wishlist.Release{wlRel(tr1, "r1", "Movie.2026.720p.WEB-DL-GRP1", 1, it.TMDBID, 2026)}
	cat.rels[wlKey(tr2, it.TMDBID)] = []wishlist.Release{wlRel(tr2, "r2", "Movie.2026.720p.WEB-DL-GRP2", 2, it.TMDBID, 2026)}
	cat.rels[wlKey(tr3, it.TMDBID)] = []wishlist.Release{wlRel(tr3, "r3", "Movie.2026.1080p.WEB-DL-GRP3", 3, it.TMDBID, 2026)}
	cat.rels[wlKey(tr4, it.TMDBID)] = []wishlist.Release{wlRel(tr4, "r4", "Movie.2026.1080p.WEB-DL-GRP4", 4, it.TMDBID, 2026)}
	for _, k := range []string{tr1 + "/r1", tr2 + "/r2", tr3 + "/r3"} {
		cat.fetchErr[k] = fmt.Errorf("downloading .torrent: %w", unit3d.ErrRateLimited)
	}

	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}}
	ann := &wlAnnouncer{}
	wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusGrabbed || got.GrabbedReleaseID == nil || *got.GrabbedReleaseID != "r4" ||
		got.GrabbedTrackerID == nil || *got.GrabbedTrackerID != tr4 {
		t.Errorf("item = %+v, want GRABBED with r4 of the 4th tracker", got)
	}
	if len(cat.fetched) != 4 || add.calls != 1 {
		t.Errorf("fetched=%v add.calls=%d, want 4 fetches and 1 AddFile", cat.fetched, add.calls)
	}
	if len(ann.grabs) != 1 || ann.grabs[0].r.ID != "r4" {
		t.Errorf("grabs = %+v, want r4", ann.grabs)
	}
}

// F4d-5: the AddOtherVersion Detail goes through redactText before being remembered and stored
// in last_detail.
func TestWorkerOtherVersionRedacts(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	add := &wlAdder{
		result: wishlist.AddResult{
			Outcome: wishlist.AddOtherVersion,
			Detail:  "another version at https://tracker.example/dl?passkey=abc123",
		},
	}
	w := wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil)

	// 1st cycle (straight from AddOtherVersion) and 2nd cycle (from the otherVer memory).
	for cycleRun := 1; cycleRun <= 2; cycleRun++ {
		w.CheckItem(ctx, it.ID)
		res, detail := wlOutcome(t, svc, it.ID)
		if res != wishlist.ResultNoMatch {
			t.Fatalf("cycle %d: last_result = %q, want no_match", cycleRun, res)
		}
		wlNoSecret(t, detail)
		for _, forbidden := range []string{"abc123", "tracker.example"} {
			if strings.Contains(detail, forbidden) {
				t.Errorf("cycle %d: last_detail %q contains %q", cycleRun, detail, forbidden)
			}
		}
	}
}

// F4d-6: if the reread (Get) before the Adder fails with an error other than ErrNotFound, it
// records last_result=error and the reason without calling Adder.
func TestWorkerRereadErrorBeforeAddingMarksError(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	// Corrupts the criteria jsonb during FetchTorrent: Get fails on Unmarshal (not
	// ErrNotFound), while mark (UPDATE of last_*) can still record the error. Cleanup restores
	// and removes the item so other tests on the shared database are not affected.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`UPDATE wishlist_items SET criteria = '{}'::jsonb, deleted_at = now() WHERE id = $1`, it.ID)
	})
	cat.onFetch = func(wishlist.TrackerRef, wishlist.Release) {
		if _, err := pool.Exec(ctx, `UPDATE wishlist_items SET criteria = '[]'::jsonb WHERE id = $1`, it.ID); err != nil {
			t.Errorf("corrupting criteria: %v", err)
		}
	}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: wlTorrent(t, pool)}}
	wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil).CheckItem(ctx, it.ID)

	if add.calls != 0 {
		t.Errorf("add.calls = %d, want 0", add.calls)
	}
	var lastResult, lastDetail string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(last_result, ''), COALESCE(last_detail, '') FROM wishlist_items WHERE id = $1`, it.ID).
		Scan(&lastResult, &lastDetail); err != nil {
		t.Fatalf("reading outcome: %v", err)
	}
	if lastResult != wishlist.ResultError || lastDetail != "failed to reread the item before adding" {
		t.Errorf("outcome = %q/%q, want error / %q", lastResult, lastDetail, "failed to reread the item before adding")
	}
}

// F4e-2: the immediate check queue serves requests one by one — several Enqueue in a row never
// put two checks in flight at once, and no request is lost.
func TestWorkerQueueServesOneAtATime(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	tr := wlTracker(t, pool, userID)
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	wlIsolateQueue(t, pool)

	const total = 4
	var inFlight atomic.Int32
	served := make(chan int, total)
	cat.onReleases = func(_ wishlist.TrackerRef, tmdbID int) {
		if inFlight.Add(1) > 1 {
			t.Error("two immediate wishlist checks at the same time")
		}
		time.Sleep(30 * time.Millisecond)
		inFlight.Add(-1)
		served <- tmdbID
	}

	w := wlNewWorker(svc, cat, &wlAdder{}, &wlAnnouncer{}, nil)
	wlRun(t, w)
	var items []wishlist.Item
	for n := 1; n <= total; n++ {
		items = append(items, wlAdd(t, svc, userID, tmdb(n), nil))
	}
	for _, it := range items {
		w.Enqueue(it.ID)
	}

	seenRels := map[int]bool{}
	for i := 0; i < len(items); i++ {
		select {
		case tmdbID := <-served:
			seenRels[tmdbID] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d requests served by the queue", i, len(items))
		}
	}
	for _, it := range items {
		if !seenRels[it.TMDBID] {
			t.Errorf("item %d was not served by the queue", it.TMDBID)
		}
	}
}

// F4e-2: asking the same id several times before the queue moves leaves ONE request — an
// operator clicking impatiently does not multiply tracker queries. Without Run nothing is
// consumed.
func TestWorkerQueueDoesNotRepeatID(t *testing.T) {
	w := wlNewWorker(nil, newWlCatalog(), &wlAdder{}, &wlAnnouncer{}, nil)
	w.Enqueue("item-1")
	w.Enqueue("item-1")
	w.Enqueue("item-1")
	if n := w.QueueLenForTest(); n != 1 {
		t.Errorf("queue with %d requests, want 1 (a repeated id does not enter twice)", n)
	}
	w.Enqueue("item-2")
	if n := w.QueueLenForTest(); n != 2 {
		t.Errorf("queue with %d requests, want 2 (the new id enters)", n)
	}
}

// F4e-2: with a full queue, the extra request is dropped AT ONCE — the caller is the API
// answering the operator, and the periodic Sweep picks the item up anyway.
func TestWorkerFullQueueDropsWithoutBlocking(t *testing.T) {
	w := wlNewWorker(nil, newWlCatalog(), &wlAdder{}, &wlAnnouncer{}, nil)
	ceiling := wishlist.QueueCapForTest()
	for i := 0; i < ceiling; i++ {
		w.Enqueue(fmt.Sprintf("item-%d", i))
	}
	if n := w.QueueLenForTest(); n != ceiling {
		t.Fatalf("queue with %d requests, want %d (the cap)", n, ceiling)
	}

	ready := make(chan struct{})
	go func() {
		w.Enqueue("item-beyond-the-cap")
		close(ready)
	}()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("Enqueue with a full queue blocked the caller")
	}
	if n := w.QueueLenForTest(); n != ceiling {
		t.Errorf("queue with %d requests after the drop, want %d", n, ceiling)
	}
}

// F4e-2: a panic inside the check of a queued item does not take the consumer down — it
// becomes an error log and the next item is served normally.
func TestWorkerQueuePanicDoesNotStopTheNext(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	tr := wlTracker(t, pool, userID)
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	wlIsolateQueue(t, pool)

	served := make(chan int, 2)
	cat.onReleases = func(_ wishlist.TrackerRef, tmdbID int) {
		if tmdbID == tmdb(1) {
			panic("the tracker catalog blew up")
		}
		served <- tmdbID
	}

	w := wlNewWorker(svc, cat, &wlAdder{}, &wlAnnouncer{}, nil)
	wlRun(t, w)
	first := wlAdd(t, svc, userID, tmdb(1), nil)
	second := wlAdd(t, svc, userID, tmdb(2), nil)
	w.Enqueue(first.ID)
	w.Enqueue(second.ID)

	select {
	case tmdbID := <-served:
		if tmdbID != second.TMDBID {
			t.Errorf("the queue served item %d, want the second one (%d)", tmdbID, second.TMDBID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the panic on the first item stopped the queue from serving the next")
	}
}

// F4e-3: criteria edited while the .torrent was being fetched — the chosen release no longer
// meets the new request: stops without adding and without recording a stale outcome.
func TestWorkerEditDuringFetchReevaluatesCriteria(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	cat.onFetch = func(wishlist.TrackerRef, wishlist.Release) {
		c := wishlist.Criteria{MinResolution: "2160p"}
		if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Criteria: &c}); err != nil {
			t.Errorf("editing criteria during the fetch: %v", err)
		}
	}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: wlTorrent(t, pool)}}
	ann := &wlAnnouncer{}
	wlNewWorker(svc, cat, add, ann, nil).CheckItem(ctx, it.ID)

	if add.calls != 0 {
		t.Errorf("add.calls = %d, want 0 (release does not meet the new criteria)", add.calls)
	}
	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusWaiting {
		t.Errorf("status = %q, want it to stay WAITING", got.Status)
	}
	if result, detail := wlOutcome(t, svc, it.ID); result != "" || detail != "" {
		t.Errorf("outcome = %q/%q, want empty (the edit reset it and nothing wrote over it)", result, detail)
	}
	if len(ann.grabs) != 0 {
		t.Errorf("grabs = %+v, want none", ann.grabs)
	}
}

// F4e-3: the outcome computed with old criteria is not written when the item was edited during
// the check — the old reason no longer holds for the new request.
func TestWorkerStaleOutcomeNotWrittenAfterEdit(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	c := wishlist.Criteria{MinSeeders: 10}
	it := wlAdd(t, svc, userID, tmdb(1), &c)

	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	cat.onReleases = func(wishlist.TrackerRef, int) {
		newOne := wishlist.Criteria{MinSeeders: 1}
		if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Criteria: &newOne}); err != nil {
			t.Errorf("editing criteria during the query: %v", err)
		}
	}
	add := &wlAdder{}
	wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil).CheckItem(ctx, it.ID)

	if result, detail := wlOutcome(t, svc, it.ID); result != "" || detail != "" {
		t.Errorf("outcome = %q/%q, want empty (a stale outcome does not write over new criteria)", result, detail)
	}
	if add.calls != 0 {
		t.Errorf("add.calls = %d, want 0", add.calls)
	}
	got, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != wishlist.StatusWaiting {
		t.Errorf("status = %q, want it to stay WAITING", got.Status)
	}
}

// F4e-3: a request that arrives with the item lock taken is not lost — when the lock is
// released, the id goes back to the immediate check queue ONCE, even with several requests in
// between.
func TestWorkerPendingRequeuesOnUnlock(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	torrentID := wlTorrent(t, pool)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
		wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, it.TMDBID, 2026),
	}
	cat.onReleases = func(wishlist.TrackerRef, int) {
		once.Do(func() { close(entered) })
		<-release
	}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: torrentID}}
	w := wlNewWorker(svc, cat, add, &wlAnnouncer{}, nil)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.CheckItem(ctx, it.ID)
	}()
	<-entered

	// Two requests with the lock taken: both skip at once and there is a single pending mark.
	w.CheckItem(ctx, it.ID)
	w.CheckItem(ctx, it.ID)
	close(release)
	wg.Wait()

	if n := w.QueueLenForTest(); n != 1 {
		t.Errorf("queue after releasing the lock = %d, want 1 (the pending one requeued once)", n)
	}
	if add.calls != 1 {
		t.Errorf("add.calls = %d, want 1 (only the check holding the lock adds)", add.calls)
	}
}

// ADR-050: there is no per item wait — each cycle checks the list again. With the wait, an
// item stamped seconds after the start of the cycle was skipped in the next one, and 30 min
// became 60.
func TestWorkerCycleChecksAgainWithoutWait(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	wlIsolateQueue(t, pool)
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	w := wlNewWorker(svc, cat, &wlAdder{}, &wlAnnouncer{}, nil)

	w.Sweep(context.Background())
	w.Sweep(context.Background())
	if n := cat.calls[wlKey(tr, it.TMDBID)]; n != 2 {
		t.Errorf("queries in two cycles = %d, want 2", n)
	}
}

// ADR-050, the case that motivated the change: the waiting movie comes out above the size
// ceiling. The latest releases loop announces ONCE, with the reason; raising the ceiling, the
// next one downloads from the very list, without querying the catalog per movie.
func TestWorkerNewsAnnouncesRefusalThenGrabs(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	wlIsolateQueue(t, pool)
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), &wishlist.Criteria{MaxSizeBytes: 8 << 30})
	other := wlAdd(t, svc, userID, tmdb(2), nil)
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK, TorrentID: wlTorrent(t, pool)}}
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, add, ann, nil)

	// The full check settles the baseline before the launch.
	w.Sweep(ctx)

	rel := wlRel(tr, "r1", "Movie.2026.1080p.WEB-DL-GRP", 11, it.TMDBID, 2026)
	rel.DownloadLink = "https://tracker.example/download/r1.CHAVE"
	smallest := wlRel(tr, "r2", "Movie.2026.HDCAM.1080p-GRP", 2, it.TMDBID, 2026)
	cat.latest[tr] = []wishlist.Release{smallest, rel, wlRel(tr, "x", "Alheio.2026.1080p.WEB-DL-GRP", 5, tmdb(9), 2026)}
	before, _ := svc.Get(ctx, it.ID)
	w.News(ctx)
	w.News(ctx)
	w.Sweep(ctx)

	if len(ann.refused) != 1 {
		t.Fatalf("refused = %+v, want ONE notice", ann.refused)
	}
	got := ann.refused[0]
	if got.it.ID != it.ID || len(got.refused) != 2 || got.refused[1].Reason != wishlist.ReasonSize ||
		!reflect.DeepEqual(got.trackerNames, []string{"Tracker A"}) {
		t.Errorf("refused = %+v, want both refused of the item on Tracker A", got)
	}
	for _, rej := range ann.refused[0].refused {
		if rej.Code != wishlist.CodeSizeAbove && rej.Code != wishlist.CodeLowQuality {
			t.Errorf("rejection code = %q, want size_above or low_quality", rej.Code)
		}
	}
	for _, rej := range got.refused {
		if rej.Release.DownloadLink != "" {
			t.Errorf("the notice carries the link with the passkey: %q", rej.Release.DownloadLink)
		}
	}
	if add.calls != 0 || len(ann.grabs) != 0 || len(ann.news) != 0 {
		t.Errorf("add=%d grabs=%d news=%d, want nothing downloaded nor another notice", add.calls, len(ann.grabs), len(ann.news))
	}
	if before.LastResult == nil || *before.LastResult != wishlist.ResultNoRelease {
		t.Errorf("last_result before = %v, want no_release", before.LastResult)
	}

	queries := cat.calls[wlKey(tr, it.TMDBID)]
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Criteria: &wishlist.Criteria{MaxSizeBytes: 15 << 30}}); err != nil {
		t.Fatalf("raising the ceiling: %v", err)
	}
	w.News(ctx)
	if final, _ := svc.Get(ctx, it.ID); final.Status != wishlist.StatusGrabbed {
		t.Errorf("status = %q, want GRABBED", final.Status)
	}
	if len(ann.grabs) != 1 || len(ann.refused) != 1 {
		t.Errorf("grabs=%d refused=%d, want the download notice and no new refusal one", len(ann.grabs), len(ann.refused))
	}
	if n := cat.calls[wlKey(tr, it.TMDBID)]; n != queries {
		t.Errorf("queries per movie = %d, want %d (downloads from the list)", n, queries)
	}
	if quiet, _ := svc.Get(ctx, other.ID); quiet.Status != wishlist.StatusWaiting {
		t.Errorf("an item without a release on the list changed to %q", quiet.Status)
	}
}

// ADR-050: with nothing to download or announce, the latest releases loop does not touch the
// item — the outcome and the queue position belong to the full check. A failing tracker does
// not take the others down.
func TestWorkerNewsTouchesNothingWithoutAction(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	wlIsolateQueue(t, pool)
	trA, trB := wlTracker(t, pool, userID), wlTracker(t, pool, userID)
	refusedOne := wlAdd(t, svc, userID, tmdb(1), &wishlist.Criteria{MaxSizeBytes: 1 << 30})
	downloadable := wlAdd(t, svc, userID, tmdb(2), nil)
	cat := newWlCatalog(wishlist.TrackerRef{ID: trA, Name: "Limited"}, wishlist.TrackerRef{ID: trB, Name: "Normal"})
	cat.errs[trA] = fmt.Errorf("querying catalog: %w", unit3d.ErrRateLimited)
	cat.latest[trB] = []wishlist.Release{
		wlRel(trB, "r1", "Movie.2026.1080p.WEB-DL-GRP", 5, refusedOne.TMDBID, 2026),
		wlRel(trB, "r2", "Movie.2026.1080p.WEB-DL-GRP", 5, downloadable.TMDBID, 2026),
	}
	add := &wlAdder{result: wishlist.AddResult{Outcome: wishlist.AddOK}}
	ann := &wlAnnouncer{}
	wlNewWorker(svc, cat, add, ann, nil).News(ctx)

	got, err := svc.Get(ctx, refusedOne.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.LastCheckedAt != nil || got.LastResult != nil {
		t.Errorf("refused item = %v/%v, the latest releases loop does not record an outcome", got.LastCheckedAt, got.LastResult)
	}
	if len(ann.refused) != 0 {
		t.Errorf("refused = %+v, without a baseline it does not announce", ann.refused)
	}
	if final, _ := svc.Get(ctx, downloadable.ID); final.Status != wishlist.StatusGrabbed || add.calls != 1 {
		t.Errorf("status = %q (add=%d), want the other movie downloaded even with a tracker down", final.Status, add.calls)
	}
}

// ADR-050: the notice of a launch outside the criteria is for who has not downloaded yet. A
// downloaded and monitored movie only announces what matches; and, with a matching release in
// the same pass, the refused one enters the history without its own notice.
func TestWorkerNoRefusalNoticeAfterGrabNorWithMatch(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	cr := wishlist.Criteria{MaxSizeBytes: 8 << 30}
	add := func(n int, watchOnly bool) wishlist.Item {
		it, _, err := svc.Add(ctx, wishlist.AddInput{TMDBID: tmdb(n), Title: "Movie", Year: 2026,
			Criteria: &cr, WatchReleases: true, WatchOnly: watchOnly}, userID)
		if err != nil {
			t.Fatalf("Add: %v", err)
		}
		return it
	}
	downloaded, monitored := add(1, false), add(2, true)
	if ok, err := svc.MarkGrabbed(ctx, downloaded.ID, wishlist.Grab{TrackerID: tr, ReleaseID: "r0", ReleaseName: "x"}); err != nil || !ok {
		t.Fatalf("MarkGrabbed: ok=%v err=%v", ok, err)
	}
	cat := newWlCatalog(wishlist.TrackerRef{ID: tr, Name: "Tracker A"})
	ann := &wlAnnouncer{}
	w := wlNewWorker(svc, cat, &wlAdder{}, ann, nil)
	for _, it := range []wishlist.Item{downloaded, monitored} {
		w.CheckItem(ctx, it.ID) // empty baseline
		cat.rels[wlKey(tr, it.TMDBID)] = []wishlist.Release{
			wlRel(tr, fmt.Sprintf("g%d", it.TMDBID), "Movie.2026.2160p.WEB-DL-GRP", 20, it.TMDBID, 2026)}
	}
	cat.rels[wlKey(tr, monitored.TMDBID)] = append(cat.rels[wlKey(tr, monitored.TMDBID)],
		wlRel(tr, "ok", "Movie.2026.1080p.WEB-DL-GRP", 5, monitored.TMDBID, 2026))

	for range 2 {
		w.CheckItem(ctx, downloaded.ID)
		w.CheckItem(ctx, monitored.ID)
	}
	if len(ann.refused) != 0 {
		t.Errorf("refused = %+v, want none", ann.refused)
	}
	if len(ann.news) != 1 || ann.news[0].r.ID != "ok" {
		t.Errorf("news = %+v, want only the matching one", ann.news)
	}
}

// ADR-050: "search again" on a downloaded and unmonitored movie rebuilds the baseline — what
// came out while nobody was looking is not a launch. Turning the notice on for a waiting movie
// does not rebuild it: it was already followed.
func TestWorkerSearchAgainRebuildsBaseline(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	if err := svc.SetBaseline(ctx, it.ID, tr); err != nil {
		t.Fatalf("SetBaseline: %v", err)
	}
	on, waiting := true, wishlist.StatusWaiting
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{WatchReleases: &on}); err != nil {
		t.Fatalf("turning the notice on: %v", err)
	}
	if b, _ := svc.Baselined(ctx, it.ID); !b[tr] {
		t.Error("turning the notice on for a waiting movie deleted the baseline")
	}
	off := false
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{WatchReleases: &off}); err != nil {
		t.Fatalf("turning the notice off: %v", err)
	}
	if ok, err := svc.MarkGrabbed(ctx, it.ID, wishlist.Grab{TrackerID: tr, ReleaseID: "r0", ReleaseName: "x"}); err != nil || !ok {
		t.Fatalf("MarkGrabbed: ok=%v err=%v", ok, err)
	}
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &waiting}); err != nil {
		t.Fatalf("searching again: %v", err)
	}
	if b, _ := svc.Baselined(ctx, it.ID); b[tr] {
		t.Error("searching again kept the old baseline")
	}
}

// Without any tracker with an API the waiting item says so.
func TestWorkerNoTrackerReason(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	wlNewWorker(svc, newWlCatalog(), &wlAdder{}, &wlAnnouncer{}, nil).CheckItem(context.Background(), it.ID)
	wlWantReason(t, svc, it.ID, wishlist.CheckNoTracker, `{}`)
}
