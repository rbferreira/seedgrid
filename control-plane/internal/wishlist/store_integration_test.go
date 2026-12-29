package wishlist_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rbferreira/seedgrid/control-plane/internal/db"
	"github.com/rbferreira/seedgrid/control-plane/internal/wishlist"
)

// wlSetup connects to the test database (skipping if not configured), applies the migrations
// and creates an exclusive user for the created_by FK. The wishlist belongs to the Cluster and
// the database is the same for every test of the run: this test's TMDB ids come from a high
// and unique range, and the assertions only look at the items the test created.
func wlSetup(t *testing.T, defaultCriteria string) (*wishlist.Service, *pgxpool.Pool, string, func(int) int) {
	t.Helper()
	dsn := os.Getenv("SEEDGRID_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SEEDGRID_TEST_DATABASE_URL not set; skipping integration test")
	}
	if err := db.Migrate(dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	var userID string
	username := fmt.Sprintf("wishlist-test-%d", time.Now().UnixNano())
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO users (username, password_hash) VALUES ($1, 'x') RETURNING id::text`,
		username).Scan(&userID); err != nil {
		t.Fatalf("creating user: %v", err)
	}
	svc := wishlist.NewService(pool, func() string { return defaultCriteria })
	base := 1_000_000_000 + int(time.Now().UnixNano()%1_000_000_000)
	return svc, pool, userID, func(n int) int { return base + n }
}

// wlAdd adds a fake movie and fails the test if it does not work.
func wlAdd(t *testing.T, svc *wishlist.Service, userID string, tmdbID int, c *wishlist.Criteria) wishlist.Item {
	t.Helper()
	it, _, err := svc.Add(context.Background(), wishlist.AddInput{
		TMDBID: tmdbID, Title: fmt.Sprintf("Movie %d", tmdbID), Year: 2026,
		ReleaseDate: "2026-05-04", Criteria: c,
	}, userID)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	return it
}

// The basic cycle: adding is born WAITING with the record stored, reading returns the same
// item, listing brings it and removing takes it off the list — and frees the movie for a new
// addition.
func TestWishlistAddGetListDelete(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()

	created := wlAdd(t, svc, userID, tmdb(1), nil)
	if created.Status != wishlist.StatusWaiting {
		t.Errorf("status = %q, want WAITING", created.Status)
	}
	if created.MediaType != "movie" || created.TMDBID != tmdb(1) {
		t.Errorf("item = %+v, want movie/%d", created, tmdb(1))
	}
	if created.Year == nil || *created.Year != 2026 {
		t.Errorf("year = %v, want 2026", created.Year)
	}
	if created.ReleaseDate == nil || created.ReleaseDate.Format("2006-01-02") != "2026-05-04" {
		t.Errorf("release_date = %v, want 2026-05-04", created.ReleaseDate)
	}
	if created.CreatedBy == nil || *created.CreatedBy != userID {
		t.Errorf("created_by = %v, want %s", created.CreatedBy, userID)
	}
	if created.WatchReleases {
		t.Error("a new item does not monitor by default")
	}

	got, err := svc.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != created.ID || got.Title != created.Title {
		t.Errorf("Get = %+v, want the created item", got)
	}

	list, err := svc.List(ctx, wishlist.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !wlContains(list, created.ID) {
		t.Errorf("List did not bring item %s", created.ID)
	}

	if err := svc.Delete(ctx, created.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := svc.Get(ctx, created.ID); !errors.Is(err, wishlist.ErrNotFound) {
		t.Errorf("Get after Delete = %v, want ErrNotFound", err)
	}
	list, _ = svc.List(ctx, wishlist.ListFilter{})
	if wlContains(list, created.ID) {
		t.Error("List still brings the removed item")
	}
	// The unique index is partial: removing frees the same movie for a new addition.
	again := wlAdd(t, svc, userID, tmdb(1), nil)
	if again.ID == created.ID {
		t.Error("adding again reused the removed row; it should be a new item")
	}
}

func wlContains(items []wishlist.Item, id string) bool {
	for _, it := range items {
		if it.ID == id {
			return true
		}
	}
	return false
}

// The same movie does not enter twice (partial index of 00051): the second Add is
// ErrDuplicate, not a database error.
func TestWishlistDuplicate(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	wlAdd(t, svc, userID, tmdb(1), nil)
	_, _, err := svc.Add(context.Background(), wishlist.AddInput{TMDBID: tmdb(1), Title: "Repetido"}, userID)
	if !errors.Is(err, wishlist.ErrDuplicate) {
		t.Fatalf("repeated Add = %v, want ErrDuplicate", err)
	}
}

// The Cluster default is read on addition and STORED on the item: given criteria replace the
// default, and changing the default later does not change who is already on the list.
func TestWishlistDefaultCriteria(t *testing.T) {
	def := `{"min_resolution":"1080p","audio":"dubbed","min_seeders":2}`
	svc, pool, userID, tmdb := wlSetup(t, def)
	ctx := context.Background()

	noCriteria := wlAdd(t, svc, userID, tmdb(1), nil)
	if noCriteria.Criteria.MinResolution != "1080p" || noCriteria.Criteria.Audio != wishlist.AudioDubbed ||
		noCriteria.Criteria.MinSeeders != 2 {
		t.Errorf("criteria = %+v, want the Cluster default", noCriteria.Criteria)
	}

	// Giving criteria (even a partial set) replaces the whole default.
	own := wishlist.Criteria{MaxResolution: "2160p"}
	withCriteria := wlAdd(t, svc, userID, tmdb(2), &own)
	if withCriteria.Criteria.MinResolution != "" || withCriteria.Criteria.MaxResolution != "2160p" {
		t.Errorf("criteria = %+v, want only the 2160p maximum", withCriteria.Criteria)
	}
	if withCriteria.Criteria.Audio != wishlist.AudioAny {
		t.Errorf("audio = %q, want any (the normalized zero)", withCriteria.Criteria.Audio)
	}

	// The default changed (hot-reload): the item already created keeps what held when it
	// entered.
	svc2 := wishlist.NewService(pool, func() string { return `{"min_resolution":"480p"}` })
	got, err := svc2.Get(ctx, noCriteria.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Criteria.MinResolution != "1080p" {
		t.Errorf("criteria after changing the default = %+v, want the original 1080p", got.Criteria)
	}
	newOne := wlAdd(t, svc2, userID, tmdb(3), nil)
	if newOne.Criteria.MinResolution != "480p" {
		t.Errorf("criteria of the new item = %+v, want the current default (480p)", newOne.Criteria)
	}
}

// Incoherent criteria and missing required data are refused before writing.
func TestWishlistInvalidInput(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()

	cases := []struct {
		name string
		in   wishlist.AddInput
	}{
		{"without tmdb_id", wishlist.AddInput{Title: "No id"}},
		{"without title", wishlist.AddInput{TMDBID: tmdb(1)}},
		{"invalid date", wishlist.AddInput{TMDBID: tmdb(1), Title: "X", ReleaseDate: "04/05/2026"}},
		{"inverted resolution", wishlist.AddInput{TMDBID: tmdb(1), Title: "X",
			Criteria: &wishlist.Criteria{MinResolution: "2160p", MaxResolution: "720p"}}},
		{"unknown audio", wishlist.AddInput{TMDBID: tmdb(1), Title: "X",
			Criteria: &wishlist.Criteria{Audio: "klingon"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := svc.Add(ctx, c.in, userID); !errors.Is(err, wishlist.ErrInvalid) {
				t.Fatalf("Add = %v, want ErrInvalid", err)
			}
		})
	}

	// The Cluster default is validated too: broken JSON does not become silent criteria.
	broken := wishlist.NewService(pool, func() string { return `{"min_resolution":` })
	if _, _, err := broken.Add(ctx, wishlist.AddInput{TMDBID: tmdb(9), Title: "X"}, userID); !errors.Is(err, wishlist.ErrInvalid) {
		t.Fatalf("Add with a broken default = %v, want ErrInvalid", err)
	}
}

// The patch only touches what came: editing the criteria does not change status or monitoring,
// and an absent field keeps the stored value.
func TestWishlistUpdatePatch(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	watch := true
	c := wishlist.Criteria{MinResolution: "720p", MinSeeders: 3}
	got, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Criteria: &c, WatchReleases: &watch})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got.Status != wishlist.StatusWaiting {
		t.Errorf("status = %q, want WAITING (not in the patch)", got.Status)
	}
	if !got.WatchReleases || got.Criteria.MinResolution != "720p" || got.Criteria.MinSeeders != 3 {
		t.Errorf("item = %+v, want monitored with 720p/3 seeders", got)
	}

	// Empty patch: nothing changes.
	same, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{})
	if err != nil {
		t.Fatalf("empty Update: %v", err)
	}
	if !same.WatchReleases || same.Criteria.MinResolution != "720p" || same.Status != wishlist.StatusWaiting {
		t.Errorf("empty Update changed the item: %+v", same)
	}
}

// The status/monitoring pair obeys the CHECKs of 00051: WATCHING always monitors, CANCELLED
// never — and a cancelled one does not turn the notice on without being reactivated first.
func TestWishlistStatusWatchCoherence(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	status := func(s string) *string { return &s }

	watching, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: status("WATCHING")})
	if err != nil {
		t.Fatalf("Update WATCHING: %v", err)
	}
	if watching.Status != wishlist.StatusWatching || !watching.WatchReleases {
		t.Errorf("item = %+v, want monitored WATCHING", watching)
	}

	cancelled, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: status("CANCELLED")})
	if err != nil {
		t.Fatalf("Update CANCELLED: %v", err)
	}
	if cancelled.Status != wishlist.StatusCancelled || cancelled.WatchReleases {
		t.Errorf("item = %+v, want CANCELLED without monitoring", cancelled)
	}

	watch := true
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{WatchReleases: &watch}); !errors.Is(err, wishlist.ErrInvalid) {
		t.Errorf("turning the notice on for a cancelled item = %v, want ErrInvalid", err)
	}
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: status("GRABBED")}); !errors.Is(err, wishlist.ErrInvalid) {
		t.Errorf("GRABBED status by the operator = %v, want ErrInvalid", err)
	}
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: status("QUALQUER")}); !errors.Is(err, wishlist.ErrInvalid) {
		t.Errorf("unknown status = %v, want ErrInvalid", err)
	}

	back, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: status("waiting")})
	if err != nil {
		t.Fatalf("reativar: %v", err)
	}
	if back.Status != wishlist.StatusWaiting {
		t.Errorf("status = %q, want WAITING (normalized)", back.Status)
	}
}

// An already downloaded item goes neither to CANCELLED nor to WATCHING (the way back to
// WAITING is in the transition table), but criteria and the new releases notice stay editable.
// The GRABBED status is set by the Worker — the test simulates it straight in the database.
func TestWishlistGrabbedKeepsStatus(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	if _, err := pool.Exec(ctx,
		`UPDATE wishlist_items SET status = 'GRABBED', grabbed_at = now() WHERE id = $1`, it.ID); err != nil {
		t.Fatalf("simulating GRABBED: %v", err)
	}

	status := wishlist.StatusCancelled
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &status}); !errors.Is(err, wishlist.ErrInvalid) {
		t.Errorf("cancelling a downloaded item = %v, want ErrInvalid", err)
	}

	watch := true
	got, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{WatchReleases: &watch})
	if err != nil {
		t.Fatalf("turning the notice on for a downloaded item: %v", err)
	}
	if got.Status != wishlist.StatusGrabbed || !got.WatchReleases {
		t.Errorf("item = %+v, want monitored GRABBED", got)
	}
}

// A missing, malformed or removed item's id is ErrNotFound — never a Postgres cast error,
// which would come out as 500 in the API.
func TestWishlistNotFound(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	if err := svc.Delete(ctx, it.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	for _, id := range []string{it.ID, "nao-e-uuid", "00000000-0000-0000-0000-000000000000"} {
		if _, err := svc.Get(ctx, id); !errors.Is(err, wishlist.ErrNotFound) {
			t.Errorf("Get(%q) = %v, want ErrNotFound", id, err)
		}
		if _, err := svc.Update(ctx, id, wishlist.UpdateInput{}); !errors.Is(err, wishlist.ErrNotFound) {
			t.Errorf("Update(%q) = %v, want ErrNotFound", id, err)
		}
		if err := svc.Delete(ctx, id); !errors.Is(err, wishlist.ErrNotFound) {
			t.Errorf("Delete(%q) = %v, want ErrNotFound", id, err)
		}
	}
}

// The listing's filters: by status and by monitored ("Watching" tab). An unknown status is an
// error, not an empty list that would look like "there are no items".
func TestWishlistListFilters(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	wait := wlAdd(t, svc, userID, tmdb(1), nil)
	monitored := wlAdd(t, svc, userID, tmdb(2), nil)
	status := wishlist.StatusWatching
	if _, err := svc.Update(ctx, monitored.ID, wishlist.UpdateInput{Status: &status}); err != nil {
		t.Fatalf("Update WATCHING: %v", err)
	}

	byStatus, err := svc.List(ctx, wishlist.ListFilter{Status: "WATCHING"})
	if err != nil {
		t.Fatalf("List WATCHING: %v", err)
	}
	if !wlContains(byStatus, monitored.ID) || wlContains(byStatus, wait.ID) {
		t.Errorf("List WATCHING = %+v, want only the monitored one", byStatus)
	}

	onlyMonitored, err := svc.List(ctx, wishlist.ListFilter{WatchingOnly: true})
	if err != nil {
		t.Fatalf("List watching: %v", err)
	}
	if !wlContains(onlyMonitored, monitored.ID) || wlContains(onlyMonitored, wait.ID) {
		t.Errorf("List watching = %+v, want only the monitored one", onlyMonitored)
	}

	if _, err := svc.List(ctx, wishlist.ListFilter{Status: "INEXISTENTE"}); !errors.Is(err, wishlist.ErrInvalid) {
		t.Errorf("List with unknown status = %v, want ErrInvalid", err)
	}
}

// wlTracker creates a fake tracker for the FKs of the release history.
func wlTracker(t *testing.T, pool *pgxpool.Pool, userID string) string {
	t.Helper()
	var id string
	name := fmt.Sprintf("wishlist-tracker-%d", time.Now().UnixNano())
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO trackers (created_by, name, announce, host)
		 VALUES ($1, $2, 'https://tracker.example/announce/k', 'tracker.example') RETURNING id::text`,
		userID, name).Scan(&id); err != nil {
		t.Fatalf("creating tracker: %v", err)
	}
	return id
}

// ByTMDB indexes the live items by TMDB id in a single query: an empty list returns an empty
// map without going to the database, and a removed item does not show up.
func TestWishlistByTMDB(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()

	empty, err := svc.ByTMDB(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("ByTMDB(nil) = %v, %v; want an empty map without error", empty, err)
	}

	a := wlAdd(t, svc, userID, tmdb(1), nil)
	b := wlAdd(t, svc, userID, tmdb(2), nil)
	got, err := svc.ByTMDB(ctx, []int{tmdb(1), tmdb(2), tmdb(3)})
	if err != nil {
		t.Fatalf("ByTMDB: %v", err)
	}
	if len(got) != 2 || got[tmdb(1)].ID != a.ID || got[tmdb(2)].ID != b.ID {
		t.Errorf("ByTMDB = %+v, want the two live items by their TMDB ids", got)
	}

	if err := svc.Delete(ctx, a.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	got, err = svc.ByTMDB(ctx, []int{tmdb(1), tmdb(2)})
	if err != nil {
		t.Fatalf("ByTMDB after Delete: %v", err)
	}
	if _, ok := got[tmdb(1)]; ok || len(got) != 1 {
		t.Errorf("ByTMDB after Delete = %+v, want only the live item", got)
	}
}

// watch_only is the "tell me about other releases" of a movie already in the Cluster: the item
// is born WATCHING with the notice on, with nothing to download.
func TestWishlistWatchOnly(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	it, created, err := svc.Add(context.Background(), wishlist.AddInput{
		TMDBID: tmdb(1), Title: "Already in the Cluster", WatchOnly: true,
	}, userID)
	if err != nil || !created {
		t.Fatalf("Add watch_only = %v, created=%v", err, created)
	}
	if it.Status != wishlist.StatusWatching || !it.WatchReleases {
		t.Errorf("item = %+v, want WATCHING with the notice on", it)
	}
}

// Adding a CANCELLED movie again reactivates the SAME row: new status and criteria, updated
// record and the last check reset. Any other live status is ErrDuplicate.
func TestWishlistReactivateCancelled(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	status := wishlist.StatusCancelled
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &status}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE wishlist_items
		 SET last_checked_at = now(), last_result = 'no_match', last_detail = 'nothing dubbed'
		 WHERE id = $1`, it.ID); err != nil {
		t.Fatalf("simulating a check: %v", err)
	}

	c := wishlist.Criteria{MinResolution: "1080p", MinSeeders: 5}
	again, created, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(1), Title: "New Record", Year: 2027, ReleaseDate: "2027-01-02", Criteria: &c,
	}, userID)
	if err != nil {
		t.Fatalf("Add over a cancelled item: %v", err)
	}
	if created {
		t.Error("reactivation reported a creation; it should reuse the row")
	}
	if again.ID != it.ID {
		t.Errorf("id = %s, want the same row %s", again.ID, it.ID)
	}
	if again.Status != wishlist.StatusWaiting || again.Title != "New Record" ||
		again.Year == nil || *again.Year != 2027 {
		t.Errorf("reactivated item = %+v, want WAITING with the new record", again)
	}
	if again.Criteria.MinResolution != "1080p" || again.Criteria.MinSeeders != 5 {
		t.Errorf("criteria = %+v, want the new ones", again.Criteria)
	}
	if again.LastCheckedAt != nil || again.LastResult != nil || again.LastDetail != nil {
		t.Errorf("last_* = %+v, want reset on reactivation", again)
	}

	// A live WAITING one is still a duplicate; GRABBED too.
	if _, _, err := svc.Add(ctx, wishlist.AddInput{TMDBID: tmdb(1), Title: "Repetido"}, userID); !errors.Is(err, wishlist.ErrDuplicate) {
		t.Errorf("Add over WAITING = %v, want ErrDuplicate", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE wishlist_items SET status = 'GRABBED' WHERE id = $1`, it.ID); err != nil {
		t.Fatalf("simulating GRABBED: %v", err)
	}
	if _, _, err := svc.Add(ctx, wishlist.AddInput{TMDBID: tmdb(1), Title: "Repetido"}, userID); !errors.Is(err, wishlist.ErrDuplicate) {
		t.Errorf("Add over GRABBED = %v, want ErrDuplicate", err)
	}

	// Reactivating as watch-only also works: the same row comes back WATCHING.
	if _, err := pool.Exec(ctx, `UPDATE wishlist_items SET status = 'CANCELLED', watch_releases = false WHERE id = $1`, it.ID); err != nil {
		t.Fatalf("cancelling again: %v", err)
	}
	watch, created, err := svc.Add(ctx, wishlist.AddInput{TMDBID: tmdb(1), Title: "New Record", WatchOnly: true}, userID)
	if err != nil || created || watch.ID != it.ID || watch.Status != wishlist.StatusWatching || !watch.WatchReleases {
		t.Errorf("watch_only reactivation = %+v (created=%v, err=%v), want the same row monitored WATCHING", watch, created, err)
	}
}

// The operator's transition table: WAITING/WATCHING/CANCELLED among themselves and only
// GRABBED→WAITING; asking for the SAME status is not an error. Going from GRABBED back to
// WAITING undoes the download recorded on the item (grabbed_* and last_* go away). GRABBED
// belongs to the Worker: simulated with direct SQL, with a fake tracker for the FK.
func TestWishlistOperatorTransitions(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tracker := wlTracker(t, pool, userID)

	prepare := func(t *testing.T, n int, from string) wishlist.Item {
		t.Helper()
		it := wlAdd(t, svc, userID, tmdb(n), nil)
		switch from {
		case wishlist.StatusWaiting:
		case wishlist.StatusGrabbed:
			if _, err := pool.Exec(ctx, `UPDATE wishlist_items SET status = 'GRABBED',
				 grabbed_tracker_id = $2, grabbed_release_id = 'r1', grabbed_release_name = 'Movie.1080p',
				 grabbed_size_bytes = 1000, grabbed_at = now(),
				 last_checked_at = now(), last_result = 'grabbed', last_detail = 'downloaded',
				 last_reason = 'grabbed', last_params = '{"release":"Movie.1080p"}'
				 WHERE id = $1`, it.ID, tracker); err != nil {
				t.Fatalf("simulating GRABBED: %v", err)
			}
		default:
			s := from
			if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &s}); err != nil {
				t.Fatalf("preparar %s: %v", from, err)
			}
		}
		return it
	}

	cases := []struct {
		de, to string
		ok     bool
	}{
		{wishlist.StatusWaiting, wishlist.StatusCancelled, true},
		{wishlist.StatusWaiting, wishlist.StatusWatching, true},
		{wishlist.StatusWatching, wishlist.StatusCancelled, true},
		{wishlist.StatusWatching, wishlist.StatusWaiting, true},
		{wishlist.StatusCancelled, wishlist.StatusWaiting, true},
		{wishlist.StatusCancelled, wishlist.StatusWatching, true},
		{wishlist.StatusGrabbed, wishlist.StatusWaiting, true},
		{wishlist.StatusGrabbed, wishlist.StatusCancelled, false},
		{wishlist.StatusGrabbed, wishlist.StatusWatching, false},
		{wishlist.StatusWaiting, wishlist.StatusWaiting, true},
		{wishlist.StatusWatching, wishlist.StatusWatching, true},
		{wishlist.StatusCancelled, wishlist.StatusCancelled, true},
	}
	for i, c := range cases {
		t.Run(c.de+"→"+c.to, func(t *testing.T) {
			it := prepare(t, i+1, c.de)
			got, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &c.to})
			if !c.ok {
				if !errors.Is(err, wishlist.ErrInvalid) {
					t.Fatalf("Update = %v, want ErrInvalid", err)
				}
				if !strings.Contains(err.Error(), c.de) || !strings.Contains(err.Error(), c.to) {
					t.Errorf("error = %q, want it to say from %s to %s", err, c.de, c.to)
				}
				return
			}
			if err != nil {
				t.Fatalf("Update: %v", err)
			}
			if got.Status != c.to {
				t.Errorf("status = %q, want %s", got.Status, c.to)
			}
			if c.de == wishlist.StatusGrabbed && c.to == wishlist.StatusWaiting {
				if got.TorrentID != nil || got.GrabbedTrackerID != nil || got.GrabbedReleaseID != nil ||
					got.GrabbedReleaseName != nil || got.GrabbedSizeBytes != nil || got.GrabbedAt != nil {
					t.Errorf("grabbed_* = %+v, want reset on searching again", got)
				}
				if got.LastCheckedAt != nil || got.LastResult != nil || got.LastDetail != nil {
					t.Errorf("last_* = %+v, want reset on searching again", got)
				}
			}
		})
	}
}

// Different criteria reset the last check (the old reason would stop being true); equal
// criteria — even written another way — do not reset.
func TestWishlistCriteriaResetLastCheck(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	markChecked := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE wishlist_items
			 SET last_checked_at = now(), last_result = 'no_match', last_detail = 'nothing dubbed'
			 WHERE id = $1`, it.ID); err != nil {
			t.Fatalf("simulating a check: %v", err)
		}
	}

	markChecked()
	c := wishlist.Criteria{MinResolution: "720p", MinSeeders: 3}
	got, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Criteria: &c})
	if err != nil {
		t.Fatalf("Update with new criteria: %v", err)
	}
	if got.LastCheckedAt != nil || got.LastResult != nil || got.LastDetail != nil {
		t.Errorf("last_* = %+v, want reset with new criteria", got)
	}

	// The same criteria (the explicit "any" audio is what is already stored): nothing resets.
	markChecked()
	same := wishlist.Criteria{MinResolution: "720p", MinSeeders: 3, Audio: "any"}
	got, err = svc.Update(ctx, it.ID, wishlist.UpdateInput{Criteria: &same})
	if err != nil {
		t.Fatalf("Update with equal criteria: %v", err)
	}
	if got.LastCheckedAt == nil || got.LastResult == nil || got.LastDetail == nil {
		t.Errorf("last_* = %+v, want preserved with equal criteria", got)
	}
}

// Removing the item deletes the release history and the baselines in the same transaction: a
// soft delete does not fire ON DELETE CASCADE, and the rows would be orphaned.
func TestWishlistDeleteClearsHistory(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	tracker := wlTracker(t, pool, userID)
	if _, err := pool.Exec(ctx, `INSERT INTO wishlist_releases (item_id, tracker_id, release_id, name)
		 VALUES ($1, $2, 'r1', 'Movie.1080p')`, it.ID, tracker); err != nil {
		t.Fatalf("inserting seen release: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO wishlist_baselines (item_id, tracker_id) VALUES ($1, $2)`,
		it.ID, tracker); err != nil {
		t.Fatalf("inserting baseline: %v", err)
	}

	if err := svc.Delete(ctx, it.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	for _, table := range []string{"wishlist_releases", "wishlist_baselines"} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE item_id = $1`, it.ID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s still has %d rows of the removed item", table, n)
		}
	}
}

// Turning off the notice of a watch-only item cancels it: without the notice it has no reason
// to exist. With a status in the same request the requested status holds — and WATCHING
// without the notice is incoherent (ErrInvalid).
func TestWishlistWatchingUnwatchCancels(t *testing.T) {
	svc, _, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	watching := wishlist.StatusWatching
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &watching}); err != nil {
		t.Fatalf("Update WATCHING: %v", err)
	}

	off := false
	got, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{WatchReleases: &off})
	if err != nil {
		t.Fatalf("turning the notice off: %v", err)
	}
	if got.Status != wishlist.StatusCancelled || got.WatchReleases {
		t.Errorf("item = %+v, want CANCELLED without the notice", got)
	}

	waiting := wishlist.StatusWaiting
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &waiting}); err != nil {
		t.Fatalf("reativar: %v", err)
	}
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &watching, WatchReleases: &off}); !errors.Is(err, wishlist.ErrInvalid) {
		t.Errorf("WATCHING without the notice = %v, want ErrInvalid", err)
	}
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &watching}); err != nil {
		t.Fatalf("Update WATCHING: %v", err)
	}
	got, err = svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &waiting, WatchReleases: &off})
	if err != nil {
		t.Fatalf("WAITING without the notice: %v", err)
	}
	if got.Status != wishlist.StatusWaiting || got.WatchReleases {
		t.Errorf("item = %+v, want WAITING without the notice (the requested status holds)", got)
	}
}

// Reactivating a CANCELLED item through Add deletes the seen release history and the baselines
// in the same transaction: whatever came out while it was cancelled does not become news.
func TestWishlistReactivateClearsHistory(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it, _, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(1), Title: "Cancelled Movie", WatchReleases: true,
	}, userID)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := svc.RecordSeen(ctx, it.ID, []wishlist.Release{{TrackerID: tr, ID: "r1", Name: "Movie.1080p"}}, false); err != nil {
		t.Fatalf("RecordSeen: %v", err)
	}
	if err := svc.SetBaseline(ctx, it.ID, tr); err != nil {
		t.Fatalf("SetBaseline: %v", err)
	}
	cancelled := wishlist.StatusCancelled
	if _, err := svc.Update(ctx, it.ID, wishlist.UpdateInput{Status: &cancelled}); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	again, created, err := svc.Add(ctx, wishlist.AddInput{
		TMDBID: tmdb(1), Title: "Reactivated Movie", WatchOnly: true,
	}, userID)
	if err != nil || created || again.ID != it.ID {
		t.Fatalf("reactivating = %+v (created=%v, err=%v), want to reactivate %s", again, created, err, it.ID)
	}
	seen, err := svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	if len(seen) != 0 {
		t.Errorf("wishlist_releases = %+v, want empty after reactivation", seen)
	}
	baselines, err := svc.Baselined(ctx, it.ID)
	if err != nil {
		t.Fatalf("Baselined: %v", err)
	}
	if len(baselines) != 0 {
		t.Errorf("wishlist_baselines = %v, want empty after reactivation", baselines)
	}
}

// Touch advances last_checked_at without touching last_result or last_detail — essential so
// monitored GRABBED items do not lose the record of the download.
func TestWishlistTouchPreservesResult(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	it := wlAdd(t, svc, userID, tmdb(1), nil)
	if err := svc.MarkChecked(ctx, it.ID, wishlist.Check{Result: wishlist.ResultNoMatch, Reason: wishlist.CheckNoMatch, Detail: "original detail"}); err != nil {
		t.Fatalf("MarkChecked: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE wishlist_items SET last_checked_at = now() - interval '1 hour' WHERE id = $1`, it.ID); err != nil {
		t.Fatalf("moving last_checked_at back: %v", err)
	}
	before, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get before: %v", err)
	}
	if err := svc.Touch(ctx, it.ID); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	after, err := svc.Get(ctx, it.ID)
	if err != nil {
		t.Fatalf("Get after: %v", err)
	}
	if after.LastCheckedAt == nil || !after.LastCheckedAt.After(*before.LastCheckedAt) {
		t.Errorf("last_checked_at = %v, want later than %v", after.LastCheckedAt, before.LastCheckedAt)
	}
	if after.LastResult == nil || *after.LastResult != wishlist.ResultNoMatch ||
		after.LastDetail == nil || *after.LastDetail != "original detail" {
		t.Errorf("Touch changed the outcome: %v / %v", after.LastResult, after.LastDetail)
	}
}

// RecordSeen: with notified=true it fills notified_at when it was still null (without
// overwriting a filled one or touching first_seen_at/name); with notified=false it does not
// change what is already in the table.
func TestWishlistRecordSeenNotifiedTransition(t *testing.T) {
	svc, pool, userID, tmdb := wlSetup(t, "{}")
	ctx := context.Background()
	tr := wlTracker(t, pool, userID)
	it := wlAdd(t, svc, userID, tmdb(1), nil)

	r := wishlist.Release{TrackerID: tr, ID: "r1", Name: "Movie.2026.1080p.WEB-DL-GRP", SizeBytes: 5 << 30}
	if err := svc.RecordSeen(ctx, it.ID, []wishlist.Release{r}, false); err != nil {
		t.Fatalf("initial RecordSeen (false): %v", err)
	}
	seen, err := svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen: %v", err)
	}
	if len(seen) != 1 || seen[0].NotifiedAt != nil {
		t.Fatalf("seen = %+v, want r1 with null notified_at", seen)
	}
	firstSeen := seen[0].FirstSeenAt

	// Repeating with notified=false changes nothing (neither name nor notified_at).
	rChanged := r
	rChanged.Name = "Other.Name"
	rChanged.SizeBytes = 9 << 30
	if err := svc.RecordSeen(ctx, it.ID, []wishlist.Release{rChanged}, false); err != nil {
		t.Fatalf("repeated RecordSeen (false): %v", err)
	}
	seen, err = svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen after false: %v", err)
	}
	if len(seen) != 1 || seen[0].NotifiedAt != nil || seen[0].Name != r.Name || !seen[0].FirstSeenAt.Equal(firstSeen) {
		t.Fatalf("seen after false = %+v, should not have changed", seen)
	}

	// Now with notified=true: fills notified_at preserving first_seen_at and name.
	if err := svc.RecordSeen(ctx, it.ID, []wishlist.Release{rChanged}, true); err != nil {
		t.Fatalf("RecordSeen (true): %v", err)
	}
	seen, err = svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen after true: %v", err)
	}
	if len(seen) != 1 || seen[0].NotifiedAt == nil || seen[0].Name != r.Name || !seen[0].FirstSeenAt.Equal(firstSeen) {
		t.Fatalf("seen after true = %+v, want notified_at filled preserving name/first_seen_at", seen)
	}

	// Moves notified_at back and repeats with true and then with false: never overwrites nor
	// erases.
	if _, err := pool.Exec(ctx,
		`UPDATE wishlist_releases SET notified_at = now() - interval '1 hour' WHERE item_id = $1`, it.ID); err != nil {
		t.Fatalf("moving notified_at back: %v", err)
	}
	seen, err = svc.Seen(ctx, it.ID)
	if err != nil {
		t.Fatalf("Seen before repeating: %v", err)
	}
	origNotified := *seen[0].NotifiedAt

	for _, notified := range []bool{true, false} {
		if err := svc.RecordSeen(ctx, it.ID, []wishlist.Release{r}, notified); err != nil {
			t.Fatalf("RecordSeen(%v): %v", notified, err)
		}
		seen, err = svc.Seen(ctx, it.ID)
		if err != nil {
			t.Fatalf("Seen after %v: %v", notified, err)
		}
		if len(seen) != 1 || seen[0].NotifiedAt == nil || !seen[0].NotifiedAt.Equal(origNotified) {
			t.Errorf("RecordSeen(%v) changed notified_at: got=%v, want=%v", notified, seen[0].NotifiedAt, origNotified)
		}
	}
}
