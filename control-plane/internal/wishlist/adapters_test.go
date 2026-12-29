package wishlist_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rbferreira/seedgrid/control-plane/internal/activity"
	"github.com/rbferreira/seedgrid/control-plane/internal/scheduler"
	"github.com/rbferreira/seedgrid/control-plane/internal/torrent"
	"github.com/rbferreira/seedgrid/control-plane/internal/torrentfile"
	"github.com/rbferreira/seedgrid/control-plane/internal/tracker"
	"github.com/rbferreira/seedgrid/control-plane/internal/trackerprofile"
	"github.com/rbferreira/seedgrid/control-plane/internal/unit3d"
	"github.com/rbferreira/seedgrid/control-plane/internal/wishlist"
)

// fakeTrackerProvider fakes tracker.Service to test CatalogAdapter without Postgres.
type fakeTrackerProvider struct {
	list    []tracker.Tracker
	secrets map[string]tracker.Secret
	listErr error
}

func (f *fakeTrackerProvider) List(context.Context) ([]tracker.Tracker, error) {
	return f.list, f.listErr
}

func (f *fakeTrackerProvider) ForPublish(_ context.Context, id string) (tracker.Secret, error) {
	sec, ok := f.secrets[id]
	if !ok {
		return tracker.Secret{}, tracker.ErrNotFound
	}
	return sec, nil
}

// fakeProfileProvider fakes trackerprofile.Service to test MovieCategoryIDs.
type fakeProfileProvider struct {
	profiles map[string]trackerprofile.Profile
	err      error
}

func (f *fakeProfileProvider) Get(_ context.Context, trackerID string) (trackerprofile.Profile, error) {
	if f.err != nil {
		return trackerprofile.Profile{}, f.err
	}
	if p, ok := f.profiles[trackerID]; ok {
		return p, nil
	}
	return trackerprofile.Empty(), nil
}

// fakeTorrentAdder fakes torrent.Service to test AdderAdapter without Postgres.
type fakeTorrentAdder struct {
	addResult torrent.Torrent
	addErr    error
	gotOpts   torrent.AddOptions
	byHash    map[string]string
	hashErr   error
}

func (f *fakeTorrentAdder) AddFile(_ context.Context, _ []byte, opts torrent.AddOptions) (torrent.Torrent, error) {
	f.gotOpts = opts
	return f.addResult, f.addErr
}

func (f *fakeTorrentAdder) IDByHash(_ context.Context, hash string) (string, error) {
	if f.hashErr != nil {
		return "", f.hashErr
	}
	return f.byHash[strings.ToLower(hash)], nil
}

// fakeActivityRecorder captures the entries the AnnouncerAdapter writes to the Feed.
type fakeActivityRecorder struct {
	entries []activity.Entry
	err     error
}

func (f *fakeActivityRecorder) Record(_ context.Context, e activity.Entry) error {
	f.entries = append(f.entries, e)
	return f.err
}

// validBencode produces a minimal .torrent that passes torrentfile.Parse.
func validBencode(name string) []byte {
	return []byte(fmt.Sprintf("d8:announce15:http://t.test/a4:infod6:lengthi1024e4:name%d:%see", len(name), name))
}

// Trackers returns ONLY the trackers with api_url AND api_token filled in.
func TestCatalogAdapter_TrackersOnlyWithAPI(t *testing.T) {
	tp := &fakeTrackerProvider{
		list: []tracker.Tracker{
			{ID: "t1", Name: "With API", APIURL: "https://t1.test", HasAPIToken: true},
			{ID: "t2", Name: "No token", APIURL: "https://t2.test", HasAPIToken: false},
			{ID: "t3", Name: "No URL", APIURL: "", HasAPIToken: true},
			{ID: "t4", Name: "Only spaces", APIURL: "   ", HasAPIToken: true},
			{ID: "t5", Name: "With API 2", APIURL: "https://t5.test", HasAPIToken: true},
		},
	}
	cat := wishlist.NewCatalogAdapter(tp, nil)
	got, err := cat.Trackers(context.Background())
	if err != nil {
		t.Fatalf("Trackers: %v", err)
	}
	if len(got) != 2 || got[0].ID != "t1" || got[1].ID != "t5" {
		t.Fatalf("Trackers = %+v, want only t1 and t5", got)
	}
}

// Releases pages up to the cap: when there is still a next page on hitting maxPages, complete
// is false; when the cursor ends within the cap, complete is true.
func TestCatalogAdapter_ReleasesPagesUpToCap(t *testing.T) {
	var pagesSeen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("page")
		pagesSeen = append(pagesSeen, p)
		w.Header().Set("Content-Type", "application/json")
		switch p {
		case "1":
			_, _ = w.Write([]byte(`{"data":[{"id":"101","attributes":{"name":"Movie 1080p","tmdb_id":550,"size":1000,"seeders":5,"download_link":"https://dl/101.key"}}],"meta":{"current_page":1},"links":{"next":"https://x/api/torrents/filter?page=2"}}`))
		case "2":
			_, _ = w.Write([]byte(`{"data":[{"id":"102","attributes":{"name":"Movie 720p","tmdb_id":550,"size":500,"seeders":2,"download_link":"https://dl/102.key"}}],"meta":{"current_page":2},"links":{"next":"https://x/api/torrents/filter?page=3"}}`))
		case "3":
			_, _ = w.Write([]byte(`{"data":[{"id":"103","attributes":{"name":"Movie 2160p","tmdb_id":550,"size":2000,"seeders":9}}],"meta":{"current_page":3},"links":{"next":null}}`))
		default:
			http.Error(w, "unexpected page", 500)
		}
	}))
	defer srv.Close()

	tp := &fakeTrackerProvider{
		secrets: map[string]tracker.Secret{"t1": {APIURL: srv.URL, APIToken: "tok-pag"}},
	}
	cat := wishlist.NewCatalogAdapter(tp, nil)
	tr := wishlist.TrackerRef{ID: "t1", Name: "Tracker A"}

	// Cap of 2 pages with 3 existing → stops at 2 with complete=false.
	rels, complete, err := cat.Releases(context.Background(), tr, 550, 2, 0)
	if err != nil {
		t.Fatalf("Releases(maxPages=2): %v", err)
	}
	if complete {
		t.Error("complete = true, want false (stopped at the cap of 2 pages with page 3 to come)")
	}
	if len(rels) != 2 || rels[0].ID != "101" || rels[1].ID != "102" {
		t.Fatalf("rels = %+v, want ids 101 and 102", rels)
	}
	if rels[0].DownloadLink != "https://dl/101.key" {
		t.Errorf("DownloadLink = %q, want the link from the listing", rels[0].DownloadLink)
	}
	if !slices.Equal(pagesSeen, []string{"1", "2"}) {
		t.Errorf("pages requested = %v, want [1 2]", pagesSeen)
	}

	// Cap of 3 pages → the cursor is exhausted and complete=true.
	pagesSeen = nil
	rels, complete, err = cat.Releases(context.Background(), tr, 550, 3, 0)
	if err != nil {
		t.Fatalf("Releases(maxPages=3): %v", err)
	}
	if !complete {
		t.Error("complete = false, want true (every page was read)")
	}
	if len(rels) != 3 || rels[2].ID != "103" {
		t.Fatalf("rels = %+v, want 3 items", rels)
	}
}

// Latest reads only the first page, without a movie filter, and brings the .torrent link of
// the listing.
func TestCatalogAdapter_LatestReadsFirstUnfilteredPage(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		requests = append(requests, q.Get("page")+"/"+q.Get("tmdbId")+"/"+q.Get("name"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"9","attributes":{"name":"New 1080p","tmdb_id":77,"size":1000,"download_link":"https://dl/9.key"}}],"meta":{"current_page":1},"links":{"next":"https://x/api/torrents/filter?page=2"}}`))
	}))
	defer srv.Close()
	tp := &fakeTrackerProvider{secrets: map[string]tracker.Secret{"t1": {APIURL: srv.URL, APIToken: "tok"}}}
	rels, err := wishlist.NewCatalogAdapter(tp, nil).Latest(context.Background(), wishlist.TrackerRef{ID: "t1", Name: "T1"})
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if len(rels) != 1 || rels[0].TrackerID != "t1" || rels[0].TMDBID != 77 || rels[0].DownloadLink != "https://dl/9.key" {
		t.Errorf("rels = %+v", rels)
	}
	if !slices.Equal(requests, []string{"1//"}) {
		t.Errorf("requests = %v, want only page 1 without a filter", requests)
	}
}

// A cursor that does not move ends the pagination at once, with complete=false: rereading the
// same page up to the cap would only spend the tracker's rate limit. After the page floor
// applied in unit3d, the only way for the cursor to repeat is a page at the int64 ceiling
// (current_page as a string, which UNIT3D sends): the +1 overflows and returns the same value.
func TestCatalogAdapter_ReleasesCursorNotAdvancing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"101","attributes":{"name":"Movie 1080p","tmdb_id":550,"size":1000}}],"meta":{"current_page":"9223372036854775807"},"links":{"next":"https://x/api/torrents/filter?page=2"}}`))
	}))
	defer srv.Close()

	tp := &fakeTrackerProvider{
		secrets: map[string]tracker.Secret{"t1": {APIURL: srv.URL, APIToken: "tok"}},
	}
	cat := wishlist.NewCatalogAdapter(tp, nil)

	rels, complete, err := cat.Releases(context.Background(), wishlist.TrackerRef{ID: "t1", Name: "T1"}, 550, 5, 0)
	if err != nil {
		t.Fatalf("Releases: %v", err)
	}
	if complete {
		t.Error("complete = true, want false when the cursor stopped moving")
	}
	if len(rels) != 2 || rels[0].ID != "101" || rels[1].ID != "101" {
		t.Fatalf("rels = %+v, want what came in the 2 pages read", rels)
	}
	if hits.Load() != 2 {
		t.Errorf("hits = %d, want 2 (stops as soon as the cursor repeats, without going to the cap of 5)", hits.Load())
	}
}

// A site that ignores the TMDB filter returns FilterIgnored=true in unit3d: the adapter keeps
// what was of the movie on the page but marks complete=false (no baseline is settled).
func TestCatalogAdapter_ReleasesIgnoredFilterIsIncomplete(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"id":"101","attributes":{"name":"Right 1080p","tmdb_id":550,"size":1000}},
			{"id":"999","attributes":{"name":"Other Work","tmdb_id":888,"size":1000}}
		],"meta":{"current_page":1},"links":{"next":"https://x/api/torrents/filter?page=2"}}`))
	}))
	defer srv.Close()

	tp := &fakeTrackerProvider{
		secrets: map[string]tracker.Secret{"t1": {APIURL: srv.URL, APIToken: "tok"}},
	}
	cat := wishlist.NewCatalogAdapter(tp, nil)

	rels, complete, err := cat.Releases(context.Background(), wishlist.TrackerRef{ID: "t1", Name: "T1"}, 550, 3, 0)
	if err != nil {
		t.Fatalf("Releases: %v", err)
	}
	if complete {
		t.Error("complete = true, want false when the site ignored the TMDB filter")
	}
	if len(rels) != 1 || rels[0].ID != "101" {
		t.Errorf("rels = %+v, want only item 101", rels)
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1 (must not keep paging when the filter was ignored)", hits.Load())
	}
}

// A 429 on the listing or on the .torrent download preserves errors.Is(err,
// unit3d.ErrRateLimited).
func TestCatalogAdapter_RateLimitedPreserved(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	tp := &fakeTrackerProvider{
		secrets: map[string]tracker.Secret{"t1": {APIURL: srv.URL, APIToken: "tok-429"}},
	}
	cat := wishlist.NewCatalogAdapter(tp, nil)
	tr := wishlist.TrackerRef{ID: "t1", Name: "T1"}

	if _, _, err := cat.Releases(context.Background(), tr, 550, 3, 0); !errors.Is(err, unit3d.ErrRateLimited) {
		t.Errorf("Releases 429 = %v, want it to satisfy errors.Is(_, unit3d.ErrRateLimited)", err)
	}
	if _, err := cat.FetchTorrent(context.Background(), tr, wishlist.Release{ID: "42", DownloadLink: srv.URL + "/dl/42.key"}); !errors.Is(err, unit3d.ErrRateLimited) {
		t.Errorf("FetchTorrent(link) 429 = %v, want it to satisfy errors.Is(_, unit3d.ErrRateLimited)", err)
	}
	if _, err := cat.FetchTorrent(context.Background(), tr, wishlist.Release{ID: "42"}); !errors.Is(err, unit3d.ErrRateLimited) {
		t.Errorf("FetchTorrent(id) 429 = %v, want it to satisfy errors.Is(_, unit3d.ErrRateLimited)", err)
	}
}

// FetchTorrent uses r.DownloadLink when filled and only falls back to /api/torrents/{id} when
// empty.
func TestCatalogAdapter_FetchTorrentUsesDownloadLinkOrID(t *testing.T) {
	want := validBencode("Movie.1080p.mkv")
	var apiHits, dlHits atomic.Int32
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/torrents/42":
			apiHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"attributes":{"download_link":"` + base + `/dl/42.pass"}}}`))
		case "/dl/42.pass":
			dlHits.Add(1)
			_, _ = w.Write(want)
		default:
			http.Error(w, "404", 404)
		}
	}))
	defer srv.Close()
	base = srv.URL

	tp := &fakeTrackerProvider{
		secrets: map[string]tracker.Secret{"t1": {APIURL: srv.URL, APIToken: "tok"}},
	}
	cat := wishlist.NewCatalogAdapter(tp, nil)
	tr := wishlist.TrackerRef{ID: "t1", Name: "T1"}

	// With DownloadLink: downloads directly without querying /api/torrents/{id}.
	got, err := cat.FetchTorrent(context.Background(), tr, wishlist.Release{ID: "42", DownloadLink: srv.URL + "/dl/42.pass"})
	if err != nil {
		t.Fatalf("FetchTorrent(with link): %v", err)
	}
	if string(got) != string(want) || apiHits.Load() != 0 || dlHits.Load() != 1 {
		t.Errorf("apiHits=%d dlHits=%d len=%d; want a direct download through DownloadLink", apiHits.Load(), dlHits.Load(), len(got))
	}

	// Without DownloadLink: queries /api/torrents/{id} and downloads.
	got, err = cat.FetchTorrent(context.Background(), tr, wishlist.Release{ID: "42"})
	if err != nil {
		t.Fatalf("FetchTorrent(by id): %v", err)
	}
	if string(got) != string(want) || apiHits.Load() != 1 || dlHits.Load() != 2 {
		t.Errorf("apiHits=%d dlHits=%d len=%d; want a fetch by id", apiHits.Load(), dlHits.Load(), len(got))
	}
}

// No secret: an error containing api_token or passkey NEVER shows up in the returned error.
// The error here is raw on purpose: unit3d already cleans its own errors before returning
// them, so a test going through it would not exercise the sanitizing — turning the function
// into "return err" would stay green. Catalog is an interface and another adapter may bring
// the error with no cleaning at all, with the token and the download link in the text.
func TestCatalogAdapter_NetworkErrorDoesNotLeakSecret(t *testing.T) {
	const secretToken = "TOKEN-SUPER-SECRETO-999"     // nolint:gosec // G101: test fixture
	const secretPasskey = "PASSKEY-SUPER-SECRETA-888" // nolint:gosec // G101: test fixture
	link := "https://tracker.example/download/42." + secretPasskey

	raw := fmt.Errorf("downloading .torrent from %s?api_token=%s: connection refused", link, secretToken)
	clean := wishlist.SanitizeTrackerErrorForTest(raw, secretToken, link)
	if clean == nil || clean.Error() == raw.Error() {
		t.Fatalf("raw error went through without cleaning: %v", clean)
	}
	if strings.Contains(clean.Error(), secretToken) || strings.Contains(clean.Error(), secretPasskey) {
		t.Errorf("secret LEAKED in the sanitized error: %v", clean)
	}
	if !strings.Contains(clean.Error(), "connection refused") {
		t.Errorf("error = %v, want the reason of the failure kept", clean)
	}

	// Cleaning the text must not cost the TYPE: each sentinel below changes the remedy in the
	// layer above, and its text shows up only once (not duplicated in the report).
	cases := []struct {
		name     string
		err      error
		sentinel error
	}{
		{"429", fmt.Errorf("querying %s: %w", link, unit3d.ErrRateLimited), unit3d.ErrRateLimited},
		{"timeout", fmt.Errorf("downloading %s: %w", link, unit3d.ErrTimeout), unit3d.ErrTimeout},
		{"canceled", fmt.Errorf("downloading %s: %w", link, context.Canceled), context.Canceled},
		{"deadline exceeded", fmt.Errorf("downloading %s: %w", link, context.DeadlineExceeded), context.DeadlineExceeded},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := wishlist.SanitizeTrackerErrorForTest(c.err, secretToken, link)
			if !errors.Is(got, c.sentinel) {
				t.Fatalf("error = %v, want it to satisfy errors.Is(_, %v)", got, c.sentinel)
			}
			if strings.Contains(got.Error(), secretToken) || strings.Contains(got.Error(), secretPasskey) {
				t.Errorf("secret LEAKED: %v", got)
			}
			if n := strings.Count(got.Error(), c.sentinel.Error()); n != 1 {
				t.Errorf("the sentinel text shows up %d times, want 1: %v", n, got)
			}
		})
	}

	// A tracker denial stays a *DeniedError (the remedy is to look at the account, not the
	// file), with the final path redacted and the status intact.
	pkOnPath := "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6" // nolint:gosec // G101: test fixture
	refusal := &unit3d.DeniedError{FinalPath: "/torrents/download/42." + pkOnPath, Status: 200}
	got := wishlist.SanitizeTrackerErrorForTest(fmt.Errorf("downloading %s: %w", link, refusal), secretToken, link)
	var still *unit3d.DeniedError
	if !errors.As(got, &still) {
		t.Fatalf("error = %v, want it to stay *unit3d.DeniedError", got)
	}
	if still.FinalPath != "/torrents/download/42.…" || still.Status != 200 {
		t.Errorf("DeniedError = %+v, want a redacted path and status 200", still)
	}
	if strings.Contains(got.Error(), pkOnPath) || strings.Contains(got.Error(), secretPasskey) {
		t.Errorf("passkey LEAKED: %v", got)
	}
}

// MovieCategoryIDs: extracts only the category terms with kind == movie; without a profile or
// without any movie term it returns known=false without error.
func TestCatalogAdapter_MovieCategoryIDs(t *testing.T) {
	pp := &fakeProfileProvider{
		profiles: map[string]trackerprofile.Profile{
			"with-movies": {
				Taxonomy: trackerprofile.Taxonomy{
					trackerprofile.AxisCategory: {
						{ID: 1, Name: "Movies", Kind: trackerprofile.KindMovie},
						{ID: 2, Name: "TV Series", Kind: trackerprofile.KindTV},
						{ID: 5, Name: "Movies 4K", Kind: trackerprofile.KindMovie},
						{ID: 7, Name: "Courses"},
					},
				},
			},
			"no-kind": {
				Taxonomy: trackerprofile.Taxonomy{
					trackerprofile.AxisCategory: {
						{ID: 2, Name: "TV Series", Kind: trackerprofile.KindTV},
						{ID: 7, Name: "Courses"},
					},
				},
			},
		},
	}
	cat := wishlist.NewCatalogAdapter(&fakeTrackerProvider{}, pp)

	ids, known, err := cat.MovieCategoryIDs(context.Background(), wishlist.TrackerRef{ID: "with-movies", Name: "A"})
	if err != nil || !known || !slices.Equal(ids, []int{1, 5}) {
		t.Fatalf("with-movies = (%v, %v, %v), want ([1 5], true, nil)", ids, known, err)
	}

	ids, known, err = cat.MovieCategoryIDs(context.Background(), wishlist.TrackerRef{ID: "no-kind", Name: "B"})
	if err != nil || known || len(ids) != 0 {
		t.Fatalf("no-kind = (%v, %v, %v), want ([], false, nil)", ids, known, err)
	}

	ids, known, err = cat.MovieCategoryIDs(context.Background(), wishlist.TrackerRef{ID: "no-profile", Name: "C"})
	if err != nil || known || len(ids) != 0 {
		t.Fatalf("no-profile = (%v, %v, %v), want ([], false, nil)", ids, known, err)
	}

	// Without an injected profile service: known=false without error.
	catNoProfile := wishlist.NewCatalogAdapter(&fakeTrackerProvider{}, nil)
	ids, known, err = catNoProfile.MovieCategoryIDs(context.Background(), wishlist.TrackerRef{ID: "with-movies", Name: "A"})
	if err != nil || known || len(ids) != 0 {
		t.Fatalf("profiles=nil = (%v, %v, %v), want ([], false, nil)", ids, known, err)
	}
}

// AdderAdapter translates each domain error of torrent.Service.AddFile into an AddResult,
// without allowing duplicates or other versions, and reusing the Scheduler's own typed errors.
func TestAdderAdapter_TranslatesDomainErrors(t *testing.T) {
	data := validBencode("Dune.2021.1080p.WEB-DL.mkv")
	meta, err := torrentfile.Parse(data)
	if err != nil {
		t.Fatalf("Parse fixture: %v", err)
	}

	t.Run("AddOK", func(t *testing.T) {
		f := &fakeTorrentAdder{addResult: torrent.Torrent{ID: "tor-1"}}
		res, err := wishlist.NewAdderAdapter(f).AddFile(context.Background(), data)
		if err != nil || res.Outcome != wishlist.AddOK || res.TorrentID != "tor-1" {
			t.Fatalf("got (%+v, %v), want AddOK tor-1", res, err)
		}
		if f.gotOpts.AllowDuplicate || f.gotOpts.AllowOtherVersion {
			t.Errorf("default options violated: %+v", f.gotOpts)
		}
	})

	t.Run("DuplicateError resolves the ID by hash", func(t *testing.T) {
		f := &fakeTorrentAdder{
			addErr: &torrent.DuplicateError{Nodes: []string{"node-1"}, Existing: "Dune.2021"},
			byHash: map[string]string{strings.ToLower(meta.InfoHash): "tor-existing"},
		}
		res, err := wishlist.NewAdderAdapter(f).AddFile(context.Background(), data)
		if err != nil || res.Outcome != wishlist.AddAlreadyHave || res.TorrentID != "tor-existing" {
			t.Fatalf("got (%+v, %v), want AddAlreadyHave tor-existing", res, err)
		}
	})

	t.Run("DuplicateError without finding the ID returns an empty TorrentID", func(t *testing.T) {
		f := &fakeTorrentAdder{
			addErr: &torrent.DuplicateError{Nodes: []string{"node-1"}},
			byHash: map[string]string{},
		}
		res, err := wishlist.NewAdderAdapter(f).AddFile(context.Background(), data)
		if err != nil || res.Outcome != wishlist.AddAlreadyHave || res.TorrentID != "" {
			t.Fatalf("got (%+v, %v), want AddAlreadyHave with an empty TorrentID", res, err)
		}
	})

	t.Run("OtherVersionsError carries the version names", func(t *testing.T) {
		f := &fakeTorrentAdder{
			addErr: &torrent.OtherVersionsError{
				Versions: []torrent.Version{{Name: "Dune.2021.720p.mkv"}, {Name: "Dune.2021.2160p.mkv"}},
			},
		}
		res, err := wishlist.NewAdderAdapter(f).AddFile(context.Background(), data)
		if err != nil || res.Outcome != wishlist.AddOtherVersion {
			t.Fatalf("got (%+v, %v), want AddOtherVersion", res, err)
		}
		if !slices.Equal(res.Versions, []string{"Dune.2021.720p.mkv", "Dune.2021.2160p.mkv"}) {
			t.Errorf("Versions = %v", res.Versions)
		}
		if !strings.Contains(res.Detail, "Dune.2021.720p.mkv") || !strings.Contains(res.Detail, "Dune.2021.2160p.mkv") {
			t.Errorf("Detail without the version names: %q", res.Detail)
		}
	})

	t.Run("NoEligibleNode carries the reason and the Nodes out", func(t *testing.T) {
		blocked := &scheduler.NoEligibleNodeError{BlockedByStorage: []string{"node-01"}}
		f := &fakeTorrentAdder{addErr: blocked}
		res, err := wishlist.NewAdderAdapter(f).AddFile(context.Background(), data)
		if err != nil || res.Outcome != wishlist.AddClusterFailed {
			t.Fatalf("got (%+v, %v), want AddClusterFailed", res, err)
		}
		if res.Reason != wishlist.CheckNoEligibleNode || !slices.Equal(res.Nodes, []string{"node-01"}) ||
			res.Detail != blocked.Error() {
			t.Errorf("result = %+v, want no_eligible_node with node-01 and %q", res, blocked.Error())
		}
	})

	t.Run("NoNodeWithSpace carries the reason", func(t *testing.T) {
		f := &fakeTorrentAdder{addErr: scheduler.ErrNoNodeWithSpace}
		res, err := wishlist.NewAdderAdapter(f).AddFile(context.Background(), data)
		if err != nil || res.Outcome != wishlist.AddClusterFailed {
			t.Fatalf("got (%+v, %v), want AddClusterFailed", res, err)
		}
		if res.Reason != wishlist.CheckNoNodeWithSpace || res.Detail != scheduler.ErrNoNodeWithSpace.Error() {
			t.Errorf("result = %+v, want no_node_with_space", res)
		}
	})

	t.Run("Unexpected error goes up as error", func(t *testing.T) {
		boom := errors.New("database is down")
		f := &fakeTorrentAdder{addErr: boom}
		if _, err := wishlist.NewAdderAdapter(f).AddFile(context.Background(), data); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
	})
}

// AnnouncerAdapter writes the four wishlist activity kinds to the Feed with the fields the
// notify templates expect.
func TestAnnouncerAdapter_FourActivityKinds(t *testing.T) {
	rec := &fakeActivityRecorder{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ann := wishlist.NewAnnouncerAdapter(rec, logger)

	year := 2021
	it := wishlist.Item{ID: "it-1", TMDBID: 438631, Title: "Dune", Year: &year}
	rel := wishlist.Release{ID: "rel-1", Name: "Dune.2021.1080p.WEB-DL.DUAL", SizeBytes: 4 << 30}

	ann.Grabbed(context.Background(), it, rel, "Tracker A", "tor-1")
	ann.NewRelease(context.Background(), it, rel, "Tracker A")
	ann.NewReleasesSummary(context.Background(), it, 7, []string{"Tracker A", "Tracker B"})
	ann.Orphaned(context.Background(), it, rel, "Tracker A", "tor-2")

	if len(rec.entries) != 4 {
		t.Fatalf("entries = %d, want 4", len(rec.entries))
	}
	wantKinds := []string{
		activity.KindWishlistGrabbed,
		activity.KindWishlistNewRelease,
		activity.KindWishlistNewReleases,
		activity.KindWishlistOrphaned,
	}
	for i, want := range wantKinds {
		if rec.entries[i].Kind != want {
			t.Errorf("entry[%d].Kind = %q, want %q", i, rec.entries[i].Kind, want)
		}
	}
	if rec.entries[0].TorrentID != "tor-1" || rec.entries[0].Detail["movie"] != "Dune (2021)" ||
		rec.entries[0].Detail["tracker"] != "Tracker A" || rec.entries[0].Detail["size_bytes"] != int64(4<<30) {
		t.Errorf("unexpected Grabbed entry: %+v", rec.entries[0])
	}
	if rec.entries[2].Detail["count"] != 7 || !strings.Contains(rec.entries[2].Message, "7 new releases of «Dune»") {
		t.Errorf("unexpected NewReleasesSummary entry: %+v", rec.entries[2])
	}
	if rec.entries[3].TorrentID != "tor-2" {
		t.Errorf("Orphaned without TorrentID: %+v", rec.entries[3])
	}
	// Silent on a write failure (best-effort) and nil-safe.
	wishlist.NewAnnouncerAdapter(nil, logger).Grabbed(context.Background(), it, rel, "Tracker A", "tor-1")
}

// The refusal notice shows the release that came closest to matching, with the reason, and
// counts the others.
func TestAnnouncerAdapter_Refused(t *testing.T) {
	rec := &fakeActivityRecorder{}
	year := 2026
	it := wishlist.Item{ID: "it-1", TMDBID: 1, Title: "The Hunger Games", Year: &year}
	cr := wishlist.Criteria{MaxSizeBytes: 8 << 30}
	_, cam := wishlist.Evaluate(cr, wishlist.Release{ID: "1", Name: "Movie.2026.HDCAM.1080p-GRP", SizeBytes: 2 << 30})
	_, big := wishlist.Evaluate(cr, wishlist.Release{ID: "2", Name: "Movie.2026.1080p.WEB-DL-GRP", SizeBytes: 11 << 30})
	wishlist.NewAnnouncerAdapter(rec, nil).Refused(context.Background(), it, []wishlist.Rejection{cam, big}, []string{"Tracker A"})

	if len(rec.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(rec.entries))
	}
	e := rec.entries[0]
	want := "Wishlist: «The Hunger Games (2026)» is out on Tracker A, but was not downloaded: size 11.0 GiB is above the maximum 8.0 GiB (and 1 more outside the criteria)"
	if e.Kind != activity.KindWishlistRefused || e.Message != want {
		t.Errorf("entry = %q / %q, want %q", e.Kind, e.Message, want)
	}
	if e.Detail["reason_code"] != wishlist.CodeSizeAbove || e.Detail["size_bytes"] != int64(11<<30) ||
		e.Detail["max_bytes"] != int64(8<<30) || e.Detail["release"] != "Movie.2026.1080p.WEB-DL-GRP" ||
		!reflect.DeepEqual(e.Detail["trackers"], []string{"Tracker A"}) {
		t.Errorf("detail = %+v, want the code and params of the refusal", e.Detail)
	}
	if e.Detail["release_id"] != "2" || e.Detail["others"] != 1 {
		t.Errorf("detail = %+v", e.Detail)
	}
}

// Cancelling the context during the pause between pages ends Releases without waiting the
// whole pause.
func TestCatalogAdapter_ReleasesPauseHonoursCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"101","attributes":{"name":"Movie 1080p","tmdb_id":550,"size":1000}}],"meta":{"current_page":1},"links":{"next":"https://x/api/torrents/filter?page=2"}}`))
	}))
	defer srv.Close()

	tp := &fakeTrackerProvider{
		secrets: map[string]tracker.Secret{"t1": {APIURL: srv.URL, APIToken: "tok"}},
	}
	cat := wishlist.NewCatalogAdapter(tp, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := cat.Releases(ctx, wishlist.TrackerRef{ID: "t1", Name: "T1"}, 550, 3, 5*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %s; the pause between pages ignored the context cancellation", d)
	}
}
