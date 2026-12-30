package tmdb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestDisabled(t *testing.T) {
	c := NewClient(func() string { return "" })
	if c.Enabled() {
		t.Fatal("Enabled() = true without key")
	}
	if _, err := c.Lookup(context.Background(), "X", 2020, false, "pt-BR"); !errors.Is(err, ErrDisabled) {
		t.Errorf("Lookup without key = %v, want ErrDisabled", err)
	}
}

// ADR-029: the key comes from a provider read per call. Changing it in the Portal (here, changing what the
// closure returns) works without recreating the client — enable/disable and change the api_key
// on the fly, without redeploy.
func TestKeyHotReload(t *testing.T) {
	key := "" // "empty in the catalog"
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.Query().Get("api_key")
		_, _ = w.Write([]byte(`{"results":[{"id":1,"title":"X","release_date":"2020-01-01"}]}`))
	}))
	defer srv.Close()
	c := NewClient(func() string { return key }).WithBase(srv.URL)

	if c.Enabled() {
		t.Error("no key in catalog, should be disabled")
	}
	key = "nova-chave" // operator filled it in the panel
	if !c.Enabled() {
		t.Error("after setting the key, should enable without recreating the client")
	}
	if _, err := c.Lookup(context.Background(), "X", 2020, false, "pt-BR"); err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if seen != "nova-chave" {
		t.Errorf("api_key sent = %q, want the CURRENT key from the provider", seen)
	}
	key = "" // operator cleared → shuts down immediately
	if c.Enabled() {
		t.Error("after clearing the key, should disable")
	}
}

func TestLookupMovie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/3/search/movie"):
			if r.URL.Query().Get("query") != "Inception" || r.URL.Query().Get("year") != "2010" {
				t.Errorf("unexpected query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"results":[{"id":27205,"title":"Inception","overview":"Cobb...","poster_path":"/x.jpg","release_date":"2010-07-15"}]}`))
		case r.URL.Path == "/3/movie/27205/external_ids":
			_, _ = w.Write([]byte(`{"imdb_id":"tt1375666"}`))
		default:
			http.Error(w, "not found", 404)
		}
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	got, err := c.Lookup(context.Background(), "Inception", 2010, false, "pt-BR")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if got.TMDBID != 27205 || got.IMDBID != "tt1375666" || got.Title != "Inception" || got.Year != 2010 {
		t.Errorf("result = %+v", got)
	}
	if got.IsTV {
		t.Errorf("IsTV = true, want movie")
	}
	if !strings.HasSuffix(got.PosterURL, "/x.jpg") {
		t.Errorf("poster = %q", got.PosterURL)
	}
}

func TestLookupTV(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/3/search/tv"):
			if r.URL.Query().Get("first_air_date_year") != "2016" {
				t.Errorf("missing first_air_date_year: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"results":[{"id":66732,"name":"Stranger Things","first_air_date":"2016-07-15"}]}`))
		case r.URL.Path == "/3/tv/66732/external_ids":
			_, _ = w.Write([]byte(`{"imdb_id":"tt4574334","tvdb_id":305288}`))
		default:
			http.Error(w, "not found", 404)
		}
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	got, err := c.Lookup(context.Background(), "Stranger Things", 2016, true, "pt-BR")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if got.TMDBID != 66732 || got.IMDBID != "tt4574334" || got.TVDBID != 305288 || !got.IsTV {
		t.Errorf("result = %+v", got)
	}
}

func TestDetailsMovie(t *testing.T) {
	// Detail in pt-BR already comes with translated title and synopsis — no need to fall back to en-US.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/3/movie/27205" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("language") != "pt-BR" {
			t.Errorf("language = %q, want pt-BR", r.URL.Query().Get("language"))
		}
		_, _ = w.Write([]byte(`{
			"id": 27205,
			"title": "A Origem",
			"original_title": "Inception",
			"overview": "Dom Cobb é um ladrão...",
			"poster_path": "/x.jpg",
			"release_date": "2010-07-15",
			"original_language": "en",
			"genres": [{"id":28,"name":"Ação"},{"id":878,"name":"Ficção Científica"}]
		}`))
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	d, err := c.Details(context.Background(), 27205, false, "pt-BR")
	if err != nil {
		t.Fatalf("Details: %v", err)
	}
	if d.Title != "A Origem" || d.OriginalName != "Inception" {
		t.Errorf("titles = %q / %q", d.Title, d.OriginalName)
	}
	if d.Year != 2010 || d.OrigLanguage != "en" {
		t.Errorf("year/lang = %d / %q", d.Year, d.OrigLanguage)
	}
	if len(d.Genres) != 2 || d.Genres[0] != "Ação" {
		t.Errorf("genres = %v", d.Genres)
	}
	if !strings.HasSuffix(d.PosterURL, "/x.jpg") {
		t.Errorf("poster = %q", d.PosterURL)
	}
	if d.IsTV {
		t.Error("IsTV = true, want movie")
	}
}

func TestDetailsTVFallbackOverviewEN(t *testing.T) {
	// TV without pt-BR translation: overview comes empty in pt-BR, needs to fall back to en-US.
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/3/tv/66732" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		calls++
		if r.URL.Query().Get("language") == "pt-BR" {
			// translated title exists, but overview came empty
			_, _ = w.Write([]byte(`{"id":66732,"name":"Stranger Things","original_name":"Stranger Things","overview":"","first_air_date":"2016-07-15","original_language":"en"}`))
			return
		}
		if r.URL.Query().Get("language") == "en-US" {
			_, _ = w.Write([]byte(`{"overview":"When a young boy vanishes..."}`))
			return
		}
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	d, err := c.Details(context.Background(), 66732, true, "pt-BR")
	if err != nil {
		t.Fatalf("Details: %v", err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (pt-BR + en-US fallback)", calls)
	}
	if !strings.HasPrefix(d.Overview, "When a young boy") {
		t.Errorf("en-US fallback overview failed: %q", d.Overview)
	}
	if !d.IsTV {
		t.Error("IsTV = false, want TV")
	}
}

func TestDetailsDisabledOrInvalid(t *testing.T) {
	c := NewClient(func() string { return "" })
	if _, err := c.Details(context.Background(), 1, false, "pt-BR"); !errors.Is(err, ErrDisabled) {
		t.Errorf("Details without key = %v, want ErrDisabled", err)
	}
	c2 := NewClient(func() string { return "k" })
	if _, err := c2.Details(context.Background(), 0, false, "pt-BR"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Details id=0 = %v, want ErrNotFound", err)
	}
}

func TestLookupNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	if _, err := c.Lookup(context.Background(), "Nada", 0, false, "pt-BR"); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty Lookup = %v, want ErrNotFound", err)
	}
}

// English content (#74): the site asks for en-US, and an empty overview is just empty —
// there is no second call, since English is already the fallback language.
func TestDetailsEnglishAsksEnUSOnce(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if got := r.URL.Query().Get("language"); got != "en-US" {
			t.Errorf("language = %q, want en-US", got)
		}
		_, _ = w.Write([]byte(`{"id":1,"title":"Inception","original_title":"Inception","overview":""}`))
	}))
	defer srv.Close()
	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	if _, err := c.Details(context.Background(), 1, false, "en"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("%d calls, want 1 (no fallback call for English)", calls)
	}
}

// TestUpcoming covers the wishlist's releases listing (ADR-049): path, common parameters
// (api_key, language, page), region in upper case and the poster/year/title conversion.
func TestUpcoming(t *testing.T) {
	var gotPath, gotKey, gotLang, gotRegion, gotPage string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		q := r.URL.Query()
		gotKey, gotLang, gotRegion, gotPage = q.Get("api_key"), q.Get("language"), q.Get("region"), q.Get("page")
		_, _ = w.Write([]byte(`{"results":[
		  {"id":10,"title":"The Beginning","original_title":"Inception","overview":"Cobb...","poster_path":"/x.jpg","release_date":"2010-07-15"},
		  {"id":11,"title":"","original_title":"Untranslated","release_date":""}
		],"page":2,"total_pages":7}`))
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	got, err := c.Upcoming(context.Background(), "pt-BR", "us", 2)
	if err != nil {
		t.Fatalf("Upcoming: %v", err)
	}
	if gotPath != "/3/movie/upcoming" {
		t.Errorf("path = %q, want /3/movie/upcoming", gotPath)
	}
	if gotKey != "k" || gotLang != "pt-BR" || gotPage != "2" {
		t.Errorf("api_key/language/page = %q/%q/%q", gotKey, gotLang, gotPage)
	}
	if gotRegion != "US" {
		t.Errorf("region = %q, want US (upper case)", gotRegion)
	}
	if got.Page != 2 || got.TotalPages != 7 || len(got.Movies) != 2 {
		t.Fatalf("page = %+v", got)
	}
	m := got.Movies[0]
	if m.TMDBID != 10 || m.Title != "The Beginning" || m.OriginalTitle != "Inception" || m.Year != 2010 || m.ReleaseDate != "2010-07-15" {
		t.Errorf("movie0 = %+v", m)
	}
	if !strings.HasSuffix(m.PosterURL, "/x.jpg") {
		t.Errorf("poster = %q", m.PosterURL)
	}
	// Without a translation and without a date: title falls back to the original, year 0,
	// empty poster.
	n := got.Movies[1]
	if n.Title != "Untranslated" || n.Year != 0 || n.PosterURL != "" || n.ReleaseDate != "" {
		t.Errorf("movie1 = %+v (want the fallback to the original, year 0, no poster)", n)
	}
}

// TestNowPlaying covers the in theaters path and the edges: page < 1 becomes 1 and an empty
// region does NOT go in the query.
func TestNowPlaying(t *testing.T) {
	var gotPath, gotPage string
	var hasRegion bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotPage = r.URL.Path, r.URL.Query().Get("page")
		hasRegion = r.URL.Query().Has("region")
		_, _ = w.Write([]byte(`{"results":[{"id":20,"title":"In Theaters","release_date":"2026-11-20"}],"page":1,"total_pages":1}`))
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	got, err := c.NowPlaying(context.Background(), "pt-BR", "", 0)
	if err != nil {
		t.Fatalf("NowPlaying: %v", err)
	}
	if gotPath != "/3/movie/now_playing" {
		t.Errorf("path = %q, want /3/movie/now_playing", gotPath)
	}
	if gotPage != "1" {
		t.Errorf("page = %q, want 1 (page < 1 becomes 1)", gotPage)
	}
	if hasRegion {
		t.Error("an empty region should not go in the query")
	}
	if len(got.Movies) != 1 || got.Movies[0].TMDBID != 20 || got.Movies[0].Year != 2026 {
		t.Errorf("movies = %+v", got.Movies)
	}
}

// An empty query (or only spaces) returns MoviePage{Page: 1} WITHOUT going to the network.
func TestSearchMoviesEmptyQuery(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	for _, q := range []string{"", "   "} {
		got, err := c.SearchMovies(context.Background(), "pt-BR", q, 0, 3)
		if err != nil {
			t.Fatalf("SearchMovies(%q): %v", q, err)
		}
		// Movies not nil: the JSON has to say "movies": [], not null.
		if got.Page != 1 || got.Movies == nil || len(got.Movies) != 0 {
			t.Errorf("SearchMovies(%q) = %+v, want page 1 with an empty (non nil) list", q, got)
		}
	}
	if requests != 0 {
		t.Errorf("requests = %d, want 0 (an empty query does not go to the network)", requests)
	}
}

// TestSearchMovies covers the search of the "Search" tab (ADR-049): path, query without
// spaces, include_adult=false, year and page — and the conversion of the results.
func TestSearchMovies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/3/search/movie" {
			t.Errorf("path = %q, want /3/search/movie", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("query") != "Inception" {
			t.Errorf("query = %q, want Inception (without the spaces)", q.Get("query"))
		}
		if q.Get("api_key") != "k" || q.Get("language") != "pt-BR" || q.Get("page") != "2" {
			t.Errorf("unexpected api_key/language/page: %s", r.URL.RawQuery)
		}
		if q.Get("include_adult") != "false" || q.Get("year") != "2010" {
			t.Errorf("unexpected include_adult/year: %s", r.URL.RawQuery)
		}
		if q.Has("region") {
			t.Error("the title search does not send a region")
		}
		_, _ = w.Write([]byte(`{"results":[{"id":27205,"title":"The Beginning","original_title":"Inception","poster_path":"/x.jpg","release_date":"2010-07-15"}],"page":2,"total_pages":4}`))
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	got, err := c.SearchMovies(context.Background(), "pt-BR", "  Inception  ", 2010, 2)
	if err != nil {
		t.Fatalf("SearchMovies: %v", err)
	}
	if got.Page != 2 || got.TotalPages != 4 || len(got.Movies) != 1 {
		t.Fatalf("page = %+v", got)
	}
	m := got.Movies[0]
	if m.TMDBID != 27205 || m.Title != "The Beginning" || m.Year != 2010 || !strings.HasSuffix(m.PosterURL, "/x.jpg") {
		t.Errorf("movie = %+v", m)
	}
}

// TestMovieByID covers the lookup by id (ADR-049): it is the record stored when the movie is
// added to the wishlist — path, key/language and the whole conversion.
func TestMovieByID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/3/movie/27205" {
			t.Errorf("path = %q, want /3/movie/27205", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("api_key") != "k" || q.Get("language") != "pt-BR" {
			t.Errorf("unexpected api_key/language: %s", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"id":27205,"title":"The Beginning","original_title":"Inception","overview":"Cobb...","poster_path":"/x.jpg","release_date":"2010-07-15"}`))
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	m, err := c.Movie(context.Background(), "pt-BR", 27205)
	if err != nil {
		t.Fatalf("Movie: %v", err)
	}
	if m.TMDBID != 27205 || m.Title != "The Beginning" || m.OriginalTitle != "Inception" {
		t.Errorf("titles = %+v", m)
	}
	if m.Year != 2010 || m.ReleaseDate != "2010-07-15" || m.Overview != "Cobb..." {
		t.Errorf("date/overview = %+v", m)
	}
	if !strings.HasSuffix(m.PosterURL, "/x.jpg") {
		t.Errorf("poster = %q", m.PosterURL)
	}
}

// An invalid id is refused without the network; a TMDB 404 becomes ErrNotFound (getJSON
// already translates it).
func TestMovieInvalidOr404(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	for _, id := range []int{0, -3} {
		if _, err := c.Movie(context.Background(), "pt-BR", id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Movie(%d) = %v, want ErrNotFound", id, err)
		}
	}
	if requests != 0 {
		t.Errorf("requests = %d, want 0 (an invalid id does not go to the network)", requests)
	}
	if _, err := c.Movie(context.Background(), "pt-BR", 999999); !errors.Is(err, ErrNotFound) {
		t.Errorf("Movie with 404 = %v, want ErrNotFound", err)
	}
}

// Without a key, the four wishlist lookups return ErrDisabled without going to the network.
func TestMoviesWithoutKey(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
	}))
	defer srv.Close()

	c := NewClient(func() string { return "" }).WithBase(srv.URL)
	ctx := context.Background()
	if _, err := c.Upcoming(ctx, "pt-BR", "US", 1); !errors.Is(err, ErrDisabled) {
		t.Errorf("Upcoming without key = %v, want ErrDisabled", err)
	}
	if _, err := c.NowPlaying(ctx, "pt-BR", "US", 1); !errors.Is(err, ErrDisabled) {
		t.Errorf("NowPlaying without key = %v, want ErrDisabled", err)
	}
	if _, err := c.SearchMovies(ctx, "pt-BR", "X", 0, 1); !errors.Is(err, ErrDisabled) {
		t.Errorf("SearchMovies without key = %v, want ErrDisabled", err)
	}
	if _, err := c.Movie(ctx, "pt-BR", 1); !errors.Is(err, ErrDisabled) {
		t.Errorf("Movie without key = %v, want ErrDisabled", err)
	}
	if requests != 0 {
		t.Errorf("requests = %d, want 0 (without a key it does not go to the network)", requests)
	}
}

// The cluster's content language reaches every TMDB request of the wishlist, and anything
// that is not pt-BR is English.
func TestMovieRequestsCarryTheLanguage(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Query().Get("language"))
		_, _ = w.Write([]byte(`{"id":1,"results":[]}`))
	}))
	defer srv.Close()

	c := NewClient(func() string { return "k" }).WithBase(srv.URL)
	ctx := context.Background()
	for lang, want := range map[string]string{"en": "en-US", "pt-BR": "pt-BR"} {
		got = nil
		_, e1 := c.Upcoming(ctx, lang, "US", 1)
		_, e2 := c.NowPlaying(ctx, lang, "US", 1)
		_, e3 := c.SearchMovies(ctx, lang, "x", 0, 1)
		_, e4 := c.Movie(ctx, lang, 1)
		if err := errors.Join(e1, e2, e3, e4); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, []string{want, want, want, want}) {
			t.Errorf("%s: language = %v, want %s on the four requests", lang, got, want)
		}
	}
}

// TestNetworkErrorDoesNotLeakKey: the http.Client error carries the whole URL, and here the key
// travels in the query (#98).
func TestNetworkErrorDoesNotLeakKey(t *testing.T) {
	srv := httptest.NewServer(nil)
	srv.Close() // connection refused: the client returns a *url.Error
	const secret = "SECRET-KEY-12345"
	_, err := NewClient(func() string { return secret }).WithBase(srv.URL).Upcoming(context.Background(), "en", "US", 1)
	if err == nil {
		t.Fatal("expected a network error, got nil")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), srv.URL) {
		t.Errorf("network error leaked the URL: %q", err)
	}
}
