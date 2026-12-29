package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rbferreira/seedgrid/control-plane/internal/api"
	"github.com/rbferreira/seedgrid/control-plane/internal/audit"
	"github.com/rbferreira/seedgrid/control-plane/internal/auth"
	"github.com/rbferreira/seedgrid/control-plane/internal/db"
	"github.com/rbferreira/seedgrid/control-plane/internal/settings"
	"github.com/rbferreira/seedgrid/control-plane/internal/tmdb"
	"github.com/rbferreira/seedgrid/control-plane/internal/users"
	"github.com/rbferreira/seedgrid/control-plane/internal/wishlist"
)

// FAKE TMDB key of the fake server: it only proves the client sends it, nobody's credential.
const wlTMDBKey = "CHAVE-FALSA-DO-TMDB-123" // nolint:gosec // G101: fake test credential

// wlSeen is what the fake TMDB received in the last call — that is how the test checks the
// region of the tunable and the requested page without going to the network.
type wlSeen struct {
	Path  string
	Query url.Values
}

// wlTMDBFake serves the four lookups the wishlist uses (ADR-049). Id 777 exists; 999 is 404,
// to exercise "movie not found".
type wlTMDBFake struct {
	srv  *httptest.Server
	last atomic.Value // wlSeen
	key  atomic.Value // string: the key the provider returns; "" = TMDB off
	hits atomic.Int32
}

// keyValue is the client's provider, read on every call (ADR-029).
func (f *wlTMDBFake) keyValue() string {
	if v, ok := f.key.Load().(string); ok {
		return v
	}
	return wlTMDBKey
}

// disable simulates the operator without a key: the client is disabled and discovery answers
// 503 without going to the network.
func (f *wlTMDBFake) disable() { f.key.Store("") }

func (f *wlTMDBFake) seen() wlSeen {
	if v, ok := f.last.Load().(wlSeen); ok {
		return v
	}
	return wlSeen{}
}

func newWlTMDBFake(t *testing.T) *wlTMDBFake {
	t.Helper()
	f := &wlTMDBFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		q := r.URL.Query()
		f.last.Store(wlSeen{Path: r.URL.Path, Query: q})
		if q.Get("api_key") != wlTMDBKey {
			http.Error(w, "not authorized", http.StatusUnauthorized)
			return
		}
		const movie = `{"id":777,"title":"The Test Movie","original_title":"Test Movie",` +
			`"overview":"Sinopse","poster_path":"/p.jpg","release_date":"2026-05-04"}`
		switch r.URL.Path {
		case "/3/movie/777":
			_, _ = fmt.Fprint(w, movie)
		case "/3/movie/upcoming", "/3/movie/now_playing", "/3/search/movie":
			_, _ = fmt.Fprintf(w, `{"results":[%s],"page":%s,"total_pages":3}`, movie, pageOr1(q.Get("page"))) // nolint:gosec // G705: fake test TMDB, the response is JSON for the Go client
		default:
			http.Error(w, "does not exist", http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// pageOr1 echoes the page received (the TMDB client already normalizes to at least 1).
func pageOr1(p string) string {
	if p == "" {
		return "1"
	}
	return p
}

// setupWishlistAPI brings up the whole router with the wishlist service and a fake TMDB,
// against the test database. It does not drop the schema: it creates its users and only cleans
// the items of the ids these tests use, to live with the other tests of the package and with
// those of the wishlist package (which run in parallel over the same database, on another id
// range).
func setupWishlistAPI(t *testing.T) (http.Handler, map[string]string, *wlTMDBFake, *settings.Store, func(string, ...any) []string) {
	t.Helper()
	return setupWishlistAPIWithChecker(t, nil)
}

func setupWishlistAPIWithChecker(t *testing.T, checker api.WishlistChecker) (http.Handler, map[string]string, *wlTMDBFake, *settings.Store, func(string, ...any) []string) {
	t.Helper()
	dsn := os.Getenv("SEEDGRID_API_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SEEDGRID_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("SEEDGRID_API_TEST_DATABASE_URL/SEEDGRID_TEST_DATABASE_URL not set; skipping integration test")
	}
	if err := db.Migrate(dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(context.Background(),
		`UPDATE wishlist_items SET deleted_at = now() WHERE deleted_at IS NULL AND tmdb_id IN (777, 999)`); err != nil {
		t.Fatalf("cleaning test items: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	authSvc := auth.NewService(pool, "reg-token")
	admin := fmt.Sprintf("admin_wl_%d", time.Now().UnixNano())
	if err := authSvc.Bootstrap(context.Background(), admin, "strong-password"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	usersSvc := users.NewService(pool)
	settingsStore := settings.New(pool)
	if err := settingsStore.Load(context.Background()); err != nil {
		t.Fatalf("settings load: %v", err)
	}
	fake := newWlTMDBFake(t)

	handler := api.NewRouter(api.Deps{
		Logger:          logger,
		Pool:            pool,
		Auth:            authSvc,
		Users:           usersSvc,
		Audit:           audit.NewRecorder(pool, logger),
		Settings:        settingsStore,
		TMDB:            tmdb.NewClient(fake.keyValue).WithBase(fake.srv.URL),
		Wishlist:        wishlist.NewService(pool, func() string { return settingsStore.String("wishlist.default_criteria") }),
		WishlistChecker: checker,
	})

	login := func(username string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
			strings.NewReader(fmt.Sprintf(`{"username":%q,"password":"strong-password"}`, username))))
		if rec.Code != http.StatusOK {
			t.Fatalf("login %s: status %d: %s", username, rec.Code, rec.Body.String())
		}
		var out struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Token
	}
	tokens := map[string]string{"Administrator": login(admin)}
	for _, role := range []string{"Publisher", "Downloader", "Viewer"} {
		uname := fmt.Sprintf("%s_wl_%d", strings.ToLower(role), time.Now().UnixNano())
		if _, err := usersSvc.Create(context.Background(), users.CreateInput{
			Username: uname, Password: "strong-password", Roles: []string{role},
		}); err != nil {
			t.Fatalf("creating %s: %v", role, err)
		}
		tokens[role] = login(uname)
	}

	query := func(sql string, args ...any) []string {
		t.Helper()
		rows, err := pool.Query(context.Background(), sql, args...)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatalf("scan: %v", err)
			}
			out = append(out, s)
		}
		return out
	}
	return handler, tokens, fake, settingsStore, query
}

// wlCall runs the authenticated request and returns status + body.
func wlCall(t *testing.T, h http.Handler, method, path, token, body string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func wlDecode(t *testing.T, body string, dst any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), dst); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
}

// wlItemOut is the projection of the item the tests check.
type wlItemOut struct {
	ID            string            `json:"id"`
	MediaType     string            `json:"media_type"`
	TMDBID        int               `json:"tmdb_id"`
	Title         string            `json:"title"`
	OriginalTitle string            `json:"original_title"`
	Year          int               `json:"year"`
	PosterURL     string            `json:"poster_url"`
	ReleaseDate   string            `json:"release_date"`
	Status        string            `json:"status"`
	WatchReleases bool              `json:"watch_releases"`
	Criteria      wishlist.Criteria `json:"criteria"`
}

// wlAddItem adds the fake movie through the API and returns the created item.
func wlAddItem(t *testing.T, h http.Handler, token, body string) wlItemOut {
	t.Helper()
	code, resp := wlCall(t, h, http.MethodPost, "/api/v1/wishlist", token, body)
	if code != http.StatusCreated {
		t.Fatalf("adding item: %d %s", code, resp)
	}
	var it wlItemOut
	wlDecode(t, resp, &it)
	return it
}

// wlErrorCode extracts the code from the platform's standard error envelope.
func wlErrorCode(t *testing.T, body string) string {
	t.Helper()
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	wlDecode(t, body, &out)
	return out.Error.Code
}

// wlForceGrabbed simulates the Worker's download straight in the database: the GRABBED status
// is not editable through the API, but the behavior of an already downloaded item has to be
// exercised.
func wlForceGrabbed(t *testing.T, query func(string, ...any) []string, id string) {
	t.Helper()
	if got := query(`UPDATE wishlist_items SET status = 'GRABBED', grabbed_at = now()
		 WHERE id = $1 RETURNING id::text`, id); len(got) != 1 {
		t.Fatalf("simulating GRABBED of item %s: %v", id, got)
	}
}

// The full cycle through the API, with the record coming from TMDB and the audit trail: adding
// is born WAITING, reading/listing return the item, editing is a patch and removing frees the
// movie.
func TestWishlistAPI_FullCycle(t *testing.T) {
	h, tokens, _, _, query := setupWishlistAPI(t)
	admin := tokens["Administrator"]

	it := wlAddItem(t, h, admin, `{"tmdb_id":777}`)
	if it.Status != wishlist.StatusWaiting || it.MediaType != "movie" || it.TMDBID != 777 {
		t.Errorf("new item = %+v, want movie/777 WAITING", it)
	}
	// The record is TMDB's, not the request body's (ADR-049).
	if it.Title != "The Test Movie" || it.OriginalTitle != "Test Movie" || it.Year != 2026 {
		t.Errorf("record = %+v, want TMDB's", it)
	}
	if !strings.HasSuffix(it.PosterURL, "/p.jpg") || !strings.HasPrefix(it.ReleaseDate, "2026-05-04") {
		t.Errorf("poster/date = %q / %q", it.PosterURL, it.ReleaseDate)
	}
	if it.WatchReleases {
		t.Error("a new item does not monitor by default")
	}
	if a := query(`SELECT action FROM audit_log WHERE path = '/api/v1/wishlist' AND method = 'POST'
		 AND action_code = 'wishlist_added' AND action_params->>'movie' = 'The Test Movie (2026)'`); len(a) == 0 {
		t.Error("the addition did not enter the audit trail with its code")
	}

	code, body := wlCall(t, h, http.MethodGet, "/api/v1/wishlist/"+it.ID, admin, "")
	if code != http.StatusOK {
		t.Fatalf("GET item: %d %s", code, body)
	}
	var got wlItemOut
	wlDecode(t, body, &got)
	if got.ID != it.ID {
		t.Errorf("GET = %+v, want the created item", got)
	}

	code, body = wlCall(t, h, http.MethodGet, "/api/v1/wishlist", admin, "")
	if code != http.StatusOK {
		t.Fatalf("GET list: %d %s", code, body)
	}
	var list struct {
		Data []wlItemOut `json:"data"`
	}
	wlDecode(t, body, &list)
	found := false
	for _, x := range list.Data {
		if x.ID == it.ID {
			found = true
		}
	}
	if !found {
		t.Errorf("the list did not bring item %s", it.ID)
	}

	// Patch: only the criteria come; status and monitoring stay as they were.
	code, body = wlCall(t, h, http.MethodPut, "/api/v1/wishlist/"+it.ID, admin,
		`{"criteria":{"min_resolution":"1080p","audio":"dubbed"}}`)
	if code != http.StatusOK {
		t.Fatalf("PUT item: %d %s", code, body)
	}
	wlDecode(t, body, &got)
	if got.Criteria.MinResolution != "1080p" || got.Criteria.Audio != wishlist.AudioDubbed ||
		got.Status != wishlist.StatusWaiting || got.WatchReleases {
		t.Errorf("item after patch = %+v, want 1080p/dubbed still WAITING without a notice", got)
	}
	if a := query(`SELECT action FROM audit_log WHERE path = $1
		 AND action_code = 'wishlist_updated' AND action_params->>'movie' = 'The Test Movie (2026)'`, "/api/v1/wishlist/"+it.ID); len(a) == 0 {
		t.Error("editing the criteria did not enter the audit trail")
	}

	code, body = wlCall(t, h, http.MethodDelete, "/api/v1/wishlist/"+it.ID, admin, "")
	if code != http.StatusOK {
		t.Fatalf("DELETE item: %d %s", code, body)
	}
	if a := query(`SELECT action FROM audit_log WHERE path = $1
		 AND action_code = 'wishlist_removed' AND action_params->>'movie' = 'The Test Movie (2026)'`, "/api/v1/wishlist/"+it.ID); len(a) == 0 {
		t.Error("the removal did not enter the audit trail")
	}
	if code, _ := wlCall(t, h, http.MethodGet, "/api/v1/wishlist/"+it.ID, admin, ""); code != http.StatusNotFound {
		t.Errorf("GET after DELETE = %d, want 404", code)
	}
	// The unique index is partial: removing frees the same movie for a new addition.
	wlAddItem(t, h, admin, `{"tmdb_id":777}`)
}

// The permissions of 00052 end to end: every role reads the list and the discovery; only who
// has wishlist:write adds and changes. The Viewer's 403 also enters the audit trail (ADR-025).
func TestWishlistAPI_Permissions(t *testing.T) {
	h, tokens, _, _, query := setupWishlistAPI(t)
	it := wlAddItem(t, h, tokens["Administrator"], `{"tmdb_id":777}`)

	for _, role := range []string{"Administrator", "Publisher", "Downloader", "Viewer"} {
		token := tokens[role]
		for _, path := range []string{"/api/v1/wishlist", "/api/v1/wishlist/" + it.ID,
			"/api/v1/wishlist/upcoming", "/api/v1/wishlist/now-playing", "/api/v1/wishlist/search?q=x"} {
			if code, body := wlCall(t, h, http.MethodGet, path, token, ""); code != http.StatusOK {
				t.Errorf("%s GET %s = %d (%s), want 200", role, path, code, body)
			}
		}
	}

	// Publisher and Downloader feed the list: editing the criteria is theirs too.
	for _, role := range []string{"Publisher", "Downloader"} {
		code, body := wlCall(t, h, http.MethodPut, "/api/v1/wishlist/"+it.ID, tokens[role],
			`{"criteria":{"min_seeders":2}}`)
		if code != http.StatusOK {
			t.Errorf("%s PUT = %d (%s), want 200", role, code, body)
		}
	}

	viewer := tokens["Viewer"]
	mutations := []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/wishlist", `{"tmdb_id":999}`},
		{http.MethodPut, "/api/v1/wishlist/" + it.ID, `{"criteria":{}}`},
		{http.MethodDelete, "/api/v1/wishlist/" + it.ID, ""},
	}
	for _, m := range mutations {
		code, body := wlCall(t, h, m.method, m.path, viewer, m.body)
		if code != http.StatusForbidden {
			t.Errorf("Viewer %s %s = %d (%s), want 403", m.method, m.path, code, body)
		}
		if got := wlErrorCode(t, body); got != "forbidden" {
			t.Errorf("code = %q, want forbidden", got)
		}
	}
	if a := query(`SELECT action FROM audit_log WHERE path = $1 AND status_code = 403`,
		"/api/v1/wishlist/"+it.ID); len(a) == 0 {
		t.Error("the Viewer's 403 did not enter the audit trail")
	}

	// Without a session, not even reading goes through.
	if code, _ := wlCall(t, h, http.MethodGet, "/api/v1/wishlist", "invalid-token", ""); code != http.StatusUnauthorized {
		t.Errorf("GET without a valid session = %d, want 401", code)
	}
}

// The API errors: duplicate is 409, malformed/missing id is 404, body and incoherent criteria
// are 400 and a movie TMDB does not know is 404 — never 500.
func TestWishlistAPI_Errors(t *testing.T) {
	h, tokens, _, _, _ := setupWishlistAPI(t)
	admin := tokens["Administrator"]
	it := wlAddItem(t, h, admin, `{"tmdb_id":777}`)

	cases := []struct {
		name   string
		method string
		path   string
		body   string
		status int
		code   string
	}{
		{"duplicate", http.MethodPost, "/api/v1/wishlist", `{"tmdb_id":777}`, http.StatusConflict, "wishlist_duplicate"},
		{"without tmdb_id", http.MethodPost, "/api/v1/wishlist", `{}`, http.StatusBadRequest, "invalid_request"},
		{"unknown field", http.MethodPost, "/api/v1/wishlist", `{"tmdb_id":777,"title":"X"}`, http.StatusBadRequest, "invalid_body"},
		{"movie not on TMDB", http.MethodPost, "/api/v1/wishlist", `{"tmdb_id":999}`, http.StatusNotFound, "movie_not_found"},
		{"incoherent criteria", http.MethodPost, "/api/v1/wishlist",
			`{"tmdb_id":777,"criteria":{"min_resolution":"2160p","max_resolution":"720p"}}`, http.StatusBadRequest, "wishlist_invalid_criteria"},
		{"malformed id", http.MethodGet, "/api/v1/wishlist/not-a-uuid", "", http.StatusNotFound, "wishlist_item_not_found"},
		{"missing id", http.MethodGet, "/api/v1/wishlist/00000000-0000-0000-0000-000000000000", "", http.StatusNotFound, "wishlist_item_not_found"},
		{"unknown status on the list", http.MethodGet, "/api/v1/wishlist?status=MISSING", "", http.StatusBadRequest, "invalid_request"},
		{"non editable status", http.MethodPut, "/api/v1/wishlist/" + it.ID, `{"status":"GRABBED"}`, http.StatusBadRequest, "invalid_request"},
		{"patch with unknown field", http.MethodPut, "/api/v1/wishlist/" + it.ID, `{"title":"X"}`, http.StatusBadRequest, "invalid_body"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, body := wlCall(t, h, c.method, c.path, admin, c.body)
			if code != c.status {
				t.Fatalf("%s %s = %d (%s), want %d", c.method, c.path, code, body, c.status)
			}
			if got := wlErrorCode(t, body); got != c.code {
				t.Errorf("code = %q, want %q", got, c.code)
			}
		})
	}
}

// The status/notice pair through the API and the audit code of each change: WATCHING monitors,
// CANCELLED does not, and an already downloaded item does not change status (but stays
// monitorable).
func TestWishlistAPI_StatusAndNotice(t *testing.T) {
	h, tokens, _, _, query := setupWishlistAPI(t)
	admin := tokens["Administrator"]
	it := wlAddItem(t, h, admin, `{"tmdb_id":777}`)
	path := "/api/v1/wishlist/" + it.ID

	put := func(body string) wlItemOut {
		t.Helper()
		code, resp := wlCall(t, h, http.MethodPut, path, admin, body)
		if code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", body, code, resp)
		}
		var out wlItemOut
		wlDecode(t, resp, &out)
		return out
	}

	if got := put(`{"status":"WATCHING"}`); got.Status != wishlist.StatusWatching || !got.WatchReleases {
		t.Errorf("item = %+v, want monitored WATCHING", got)
	}
	if a := query(`SELECT action FROM audit_log WHERE path = $1
		 AND action_code = 'wishlist_watched' AND action_params->>'movie' = 'The Test Movie (2026)'`, path); len(a) == 0 {
		t.Error("watching did not enter the audit trail")
	}

	if got := put(`{"status":"CANCELLED"}`); got.Status != wishlist.StatusCancelled || got.WatchReleases {
		t.Errorf("item = %+v, want CANCELLED without the notice", got)
	}
	if code, _ := wlCall(t, h, http.MethodPut, path, admin, `{"watch_releases":true}`); code != http.StatusBadRequest {
		t.Errorf("turning the notice on for a cancelled item = %d, want 400", code)
	}

	if got := put(`{"status":"waiting"}`); got.Status != wishlist.StatusWaiting {
		t.Errorf("status = %q, want WAITING (the service normalizes)", got.Status)
	}
	if got := put(`{"watch_releases":true}`); !got.WatchReleases || got.Status != wishlist.StatusWaiting {
		t.Errorf("item = %+v, want WAITING with the notice on", got)
	}
	if a := query(`SELECT action FROM audit_log WHERE path = $1
		 AND action_code = 'wishlist_updated' AND action_params->>'movie' = 'The Test Movie (2026)'`, path); len(a) == 0 {
		t.Error("turning the notice on did not enter the audit trail")
	}

	// Downloaded (status set by the Worker): goes neither to CANCELLED nor to WATCHING (the
	// error says from/to), but stays monitorable — and may go back to WAITING ("search
	// again").
	wlForceGrabbed(t, query, it.ID)
	for _, target := range []string{"CANCELLED", "WATCHING"} {
		code, body := wlCall(t, h, http.MethodPut, path, admin, `{"status":"`+target+`"}`)
		if code != http.StatusBadRequest {
			t.Errorf("GRABBED→%s = %d (%s), want 400", target, code, body)
		}
		if !strings.Contains(body, "GRABBED") || !strings.Contains(body, target) {
			t.Errorf("error = %q, want it to say from GRABBED to %s", body, target)
		}
	}
	if got := put(`{"criteria":{"min_seeders":5}}`); got.Status != wishlist.StatusGrabbed || got.Criteria.MinSeeders != 5 {
		t.Errorf("item = %+v, want GRABBED with the new criteria", got)
	}
	if got := put(`{"status":"WAITING"}`); got.Status != wishlist.StatusWaiting {
		t.Errorf("item = %+v, want WAITING (search again)", got)
	}
}

// wlPageOut is the TMDB listing page as the API returns it, with the wishlist annotation (null
// when the movie is not on the list).
type wlPageOut struct {
	Movies []struct {
		TMDBID   int    `json:"tmdb_id"`
		Title    string `json:"title"`
		Wishlist *struct {
			ID            string `json:"id"`
			Status        string `json:"status"`
			WatchReleases bool   `json:"watch_releases"`
		} `json:"wishlist"`
	} `json:"movies"`
	Page       int `json:"page"`
	TotalPages int `json:"total_pages"`
}

// Discovery (Coming soon / In theaters / Search): the region comes from the
// wishlist.tmdb_region tunable (default US, empty = no filter), the language from
// notify.language, the page is passed on, an empty search does not go to the network and
// without a key the answer is 503 — also without network.
func TestWishlistAPI_Discovery(t *testing.T) {
	h, tokens, fake, store, _ := setupWishlistAPI(t)
	admin := tokens["Administrator"]
	ctx := context.Background()
	// The region override stays in the shared database: restore the default at the end.
	t.Cleanup(func() { _ = store.Reset(ctx, "wishlist.tmdb_region", "test") })

	get := func(path string) (int, string) {
		t.Helper()
		return wlCall(t, h, http.MethodGet, path, admin, "")
	}

	code, body := get("/api/v1/wishlist/upcoming?page=2")
	if code != http.StatusOK {
		t.Fatalf("upcoming: %d %s", code, body)
	}
	var page wlPageOut
	wlDecode(t, body, &page)
	if len(page.Movies) != 1 || page.Movies[0].TMDBID != 777 || page.Page != 2 || page.TotalPages != 3 {
		t.Errorf("page = %+v, want movie 777 on page 2 of 3", page)
	}
	seen := fake.seen()
	if seen.Path != "/3/movie/upcoming" || seen.Query.Get("region") != "US" || seen.Query.Get("page") != "2" ||
		seen.Query.Get("language") != "en-US" {
		t.Errorf("TMDB received %s %v, want upcoming region=US language=en-US page=2 (catalog defaults)", seen.Path, seen.Query)
	}

	// A region edited in the panel holds at once (hot-reload), in upper case for TMDB.
	if err := store.Set(ctx, "wishlist.tmdb_region", "br", "test"); err != nil {
		t.Fatalf("set region: %v", err)
	}
	if code, body := get("/api/v1/wishlist/now-playing"); code != http.StatusOK {
		t.Fatalf("now-playing: %d %s", code, body)
	}
	seen = fake.seen()
	if seen.Path != "/3/movie/now_playing" || seen.Query.Get("region") != "BR" {
		t.Errorf("TMDB received %s region=%q, want now_playing BR", seen.Path, seen.Query.Get("region"))
	}

	// Empty region = no filter: the parameter does not even go in the query.
	if err := store.Set(ctx, "wishlist.tmdb_region", "", "test"); err != nil {
		t.Fatalf("clearing region: %v", err)
	}
	if code, body := get("/api/v1/wishlist/upcoming"); code != http.StatusOK {
		t.Fatalf("upcoming without region: %d %s", code, body)
	}
	if fake.seen().Query.Has("region") {
		t.Errorf("the empty region was still sent: %v", fake.seen().Query)
	}

	code, body = get("/api/v1/wishlist/search?q=matrix&year=2020")
	if code != http.StatusOK {
		t.Fatalf("search: %d %s", code, body)
	}
	seen = fake.seen()
	if seen.Path != "/3/search/movie" || seen.Query.Get("query") != "matrix" || seen.Query.Get("year") != "2020" {
		t.Errorf("TMDB received %s %v, want search query=matrix year=2020", seen.Path, seen.Query)
	}

	// Search without q: empty page without going to the network.
	before := fake.hits.Load()
	code, body = get("/api/v1/wishlist/search")
	if code != http.StatusOK {
		t.Fatalf("empty search: %d %s", code, body)
	}
	wlDecode(t, body, &page)
	if len(page.Movies) != 0 {
		t.Errorf("empty search = %+v, want an empty list", page)
	}
	if fake.hits.Load() != before {
		t.Error("the empty search queried TMDB")
	}

	// Without a key: 503 with its own code, without going to the network.
	fake.disable()
	before = fake.hits.Load()
	for _, path := range []string{"/api/v1/wishlist/upcoming", "/api/v1/wishlist/now-playing", "/api/v1/wishlist/search?q=x"} {
		code, body := get(path)
		if code != http.StatusServiceUnavailable {
			t.Errorf("%s without key = %d (%s), want 503", path, code, body)
		}
		if got := wlErrorCode(t, body); got != "tmdb_disabled" {
			t.Errorf("code = %q, want tmdb_disabled", got)
		}
	}
	if fake.hits.Load() != before {
		t.Error("without a key, discovery queried TMDB")
	}
}

// The three listings annotate each movie with its wishlist item: who is on the list comes with
// id/status/notice; who is not, with wishlist null. The three routes go through the same path
// (one ByTMDB query per page).
func TestWishlistAPI_AnnotatedLists(t *testing.T) {
	h, tokens, _, _, _ := setupWishlistAPI(t)
	admin := tokens["Administrator"]
	routes := []string{"/api/v1/wishlist/upcoming", "/api/v1/wishlist/now-playing", "/api/v1/wishlist/search?q=x"}

	check := func(wantItem bool, id string) {
		t.Helper()
		for _, route := range routes {
			code, body := wlCall(t, h, http.MethodGet, route, admin, "")
			if code != http.StatusOK {
				t.Fatalf("%s: %d %s", route, code, body)
			}
			var page wlPageOut
			wlDecode(t, body, &page)
			if len(page.Movies) != 1 || page.Movies[0].TMDBID != 777 {
				t.Fatalf("%s = %+v, want movie 777", route, page)
			}
			w := page.Movies[0].Wishlist
			if !wantItem {
				if w != nil {
					t.Errorf("%s: wishlist = %+v, want null (movie off the list)", route, w)
				}
				continue
			}
			if w == nil || w.ID != id || w.Status != wishlist.StatusWaiting || w.WatchReleases {
				t.Errorf("%s: wishlist = %+v, want item %s WAITING without the notice", route, w, id)
			}
		}
	}

	check(false, "")
	it := wlAddItem(t, h, admin, `{"tmdb_id":777}`)
	check(true, it.ID)
}

// watch_only through the API: the item is born WATCHING with the notice on and the trail says
// it started watching the releases.
func TestWishlistAPI_WatchOnly(t *testing.T) {
	h, tokens, _, _, query := setupWishlistAPI(t)
	it := wlAddItem(t, h, tokens["Administrator"], `{"tmdb_id":777,"watch_only":true}`)
	if it.Status != wishlist.StatusWatching || !it.WatchReleases {
		t.Errorf("item = %+v, want WATCHING with the notice on", it)
	}
	if a := query(`SELECT action FROM audit_log WHERE path = '/api/v1/wishlist' AND method = 'POST'
		 AND action_code = 'wishlist_watched' AND action_params->>'movie' = 'The Test Movie (2026)'`); len(a) == 0 {
		t.Error("watching the releases did not enter the audit trail")
	}
}

// Adding a cancelled movie again through the API reactivates the same row: 200 (nothing was
// created), same id and new criteria. A live WAITING item is still 409.
func TestWishlistAPI_Reactivation(t *testing.T) {
	h, tokens, _, _, query := setupWishlistAPI(t)
	admin := tokens["Administrator"]
	it := wlAddItem(t, h, admin, `{"tmdb_id":777}`)
	path := "/api/v1/wishlist/" + it.ID
	if code, body := wlCall(t, h, http.MethodPut, path, admin, `{"status":"CANCELLED"}`); code != http.StatusOK {
		t.Fatalf("cancel: %d %s", code, body)
	}

	code, body := wlCall(t, h, http.MethodPost, "/api/v1/wishlist", admin,
		`{"tmdb_id":777,"criteria":{"min_seeders":4}}`)
	if code != http.StatusOK {
		t.Fatalf("POST over cancelled = %d (%s), want 200 (reactivation)", code, body)
	}
	var got wlItemOut
	wlDecode(t, body, &got)
	if got.ID != it.ID || got.Status != wishlist.StatusWaiting || got.Criteria.MinSeeders != 4 {
		t.Errorf("item = %+v, want the same row %s WAITING with 4 seeders", got, it.ID)
	}
	if a := query(`SELECT action FROM audit_log WHERE path = '/api/v1/wishlist' AND method = 'POST'
		 AND action_code = 'wishlist_reactivated' AND action_params->>'movie' = 'The Test Movie (2026)'`); len(a) == 0 {
		t.Error("the reactivation did not enter the audit trail")
	}
	if code, _ := wlCall(t, h, http.MethodPost, "/api/v1/wishlist", admin, `{"tmdb_id":777}`); code != http.StatusConflict {
		t.Errorf("POST over WAITING = %d, want 409", code)
	}
}

// Turning off the notice of a watch-only item through the API cancels it. WATCHING asked
// together with the notice off is 400.
func TestWishlistAPI_TurnNoticeOff(t *testing.T) {
	h, tokens, _, _, query := setupWishlistAPI(t)
	admin := tokens["Administrator"]
	it := wlAddItem(t, h, admin, `{"tmdb_id":777}`)
	path := "/api/v1/wishlist/" + it.ID
	if code, body := wlCall(t, h, http.MethodPut, path, admin, `{"status":"WATCHING"}`); code != http.StatusOK {
		t.Fatalf("WATCHING: %d %s", code, body)
	}

	code, body := wlCall(t, h, http.MethodPut, path, admin, `{"watch_releases":false}`)
	if code != http.StatusOK {
		t.Fatalf("turning the notice off: %d %s", code, body)
	}
	var got wlItemOut
	wlDecode(t, body, &got)
	if got.Status != wishlist.StatusCancelled || got.WatchReleases {
		t.Errorf("item = %+v, want CANCELLED without the notice", got)
	}
	if a := query(`SELECT action FROM audit_log WHERE path = $1
		 AND action_code = 'wishlist_updated' AND action_params->>'movie' = 'The Test Movie (2026)'`, path); len(a) == 0 {
		t.Error("the update did not enter the audit trail")
	}
	if code, _ := wlCall(t, h, http.MethodPut, path, admin, `{"status":"WATCHING","watch_releases":false}`); code != http.StatusBadRequest {
		t.Errorf("WATCHING without the notice = %d, want 400", code)
	}
}

// wlCheckerFake records the ids asked of the Worker's queue. The request is synchronous and
// non blocking: the API only enqueues, who checks (with its own deadline and pause) is the
// Worker.
type wlCheckerFake struct {
	ch chan string
}

func newWlCheckerFake() *wlCheckerFake {
	return &wlCheckerFake{ch: make(chan string, 16)}
}

func (f *wlCheckerFake) Enqueue(id string) {
	f.ch <- id
}

func (f *wlCheckerFake) expect(t *testing.T, wantID, label string) {
	t.Helper()
	select {
	case id := <-f.ch:
		if id != wantID {
			t.Fatalf("%s: Enqueue(%q), want %q", label, id, wantID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: immediate check was not asked", label)
	}
}

func (f *wlCheckerFake) expectNone(t *testing.T, label string) {
	t.Helper()
	select {
	case id := <-f.ch:
		t.Fatalf("%s: Enqueue(%q) asked for a check when it should not", label, id)
	case <-time.After(150 * time.Millisecond):
	}
}

// Immediate check (ADR-049): POST (creation and reactivation) and PUT that takes to WAITING,
// turns the notice on or changes the criteria of a WAITING one ask for the check in the
// Worker's queue (Enqueue). Cancelling, repeating equal criteria or editing criteria of a
// GRABBED do not.
func TestWishlistAPI_ImmediateCheck(t *testing.T) {
	checker := newWlCheckerFake()
	h, tokens, _, _, query := setupWishlistAPIWithChecker(t, checker)
	admin := tokens["Administrator"]

	// 1. POST (creation) asks for the immediate check.
	it := wlAddItem(t, h, admin, `{"tmdb_id":777}`)
	checker.expect(t, it.ID, "POST creation")
	path := "/api/v1/wishlist/" + it.ID

	// 2. PUT changing the criteria of a WAITING item asks for the immediate check.
	if code, body := wlCall(t, h, http.MethodPut, path, admin, `{"criteria":{"min_resolution":"1080p"}}`); code != http.StatusOK {
		t.Fatalf("PUT criteria: %d %s", code, body)
	}
	checker.expect(t, it.ID, "PUT new criteria on WAITING")

	// 3. PUT repeating the SAME criteria does not fire.
	if code, body := wlCall(t, h, http.MethodPut, path, admin, `{"criteria":{"min_resolution":"1080p"}}`); code != http.StatusOK {
		t.Fatalf("PUT equal criteria: %d %s", code, body)
	}
	checker.expectNone(t, "PUT equal criteria")

	// 4. PUT turning the notice on asks for the immediate check.
	if code, body := wlCall(t, h, http.MethodPut, path, admin, `{"watch_releases":true}`); code != http.StatusOK {
		t.Fatalf("PUT watch_releases=true: %d %s", code, body)
	}
	checker.expect(t, it.ID, "PUT turn notice on")

	// 5. PUT cancelling does NOT ask.
	if code, body := wlCall(t, h, http.MethodPut, path, admin, `{"status":"CANCELLED"}`); code != http.StatusOK {
		t.Fatalf("PUT CANCELLED: %d %s", code, body)
	}
	checker.expectNone(t, "PUT CANCELLED")

	// 6. POST reactivating a CANCELLED item asks for the immediate check.
	if code, body := wlCall(t, h, http.MethodPost, "/api/v1/wishlist", admin, `{"tmdb_id":777}`); code != http.StatusOK {
		t.Fatalf("POST reactivation: %d %s", code, body)
	}
	checker.expect(t, it.ID, "POST reactivation")

	// 7. On GRABBED: changing criteria does NOT fire; going back to WAITING fires.
	wlForceGrabbed(t, query, it.ID)
	if code, body := wlCall(t, h, http.MethodPut, path, admin, `{"criteria":{"min_seeders":3}}`); code != http.StatusOK {
		t.Fatalf("PUT criteria on GRABBED: %d %s", code, body)
	}
	checker.expectNone(t, "PUT criteria on GRABBED")

	if code, body := wlCall(t, h, http.MethodPut, path, admin, `{"status":"WAITING"}`); code != http.StatusOK {
		t.Fatalf("PUT GRABBED->WAITING: %d %s", code, body)
	}
	checker.expect(t, it.ID, "PUT GRABBED->WAITING")
}
