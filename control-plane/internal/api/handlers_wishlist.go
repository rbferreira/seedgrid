// Handlers of the Cluster's wishlist (ADR-049): CRUD of the items, the TMDB discovery
// listings (Coming soon, In theaters and Search) and the request for an immediate check.
// Evaluating releases and downloading belong to the Worker — here there is persistence, the
// endpoints and the Enqueue.
package api

import (
	"errors"
	"net/http"
	"reflect"
	"strconv"

	"github.com/rbferreira/seedgrid/control-plane/internal/httpx"
	"github.com/rbferreira/seedgrid/control-plane/internal/tmdb"
	"github.com/rbferreira/seedgrid/control-plane/internal/wishlist"
)

// triggerWishlistCheck asks for the immediate check of the item in the Worker's queue, which
// serves them one by one, with a pause between items and its own deadline per item (ADR-049).
// The request does not block the HTTP response and does not inherit the request's
// cancellation; a full queue or a repeated id is dropped, and the periodic cycle picks the
// item up. Without an injected Worker (tests), it does nothing.
func triggerWishlistCheck(d Deps, id string) {
	if d.WishlistChecker == nil || id == "" {
		return
	}
	d.WishlistChecker.Enqueue(id)
}

// wishlistError maps the wishlist service errors to HTTP responses.
func wishlistError(w http.ResponseWriter, d Deps, err error) {
	switch {
	case errors.Is(err, wishlist.ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, "wishlist_item_not_found", "wishlist item not found")
	case errors.Is(err, wishlist.ErrDuplicate):
		httpx.WriteError(w, http.StatusConflict, "wishlist_duplicate", "this movie is already on the wishlist")
	case errors.Is(err, wishlist.ErrInvalidCriteria):
		// The message already says what is wrong with the criteria — passed on as it is.
		httpx.WriteError(w, http.StatusBadRequest, "wishlist_invalid_criteria", err.Error())
	case errors.Is(err, wishlist.ErrInvalid):
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	default:
		d.Logger.Error("wishlist", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "failed to process the wishlist")
	}
}

// tmdbError maps the TMDB client errors. Without a key there is no discovery — the operator
// has to set it in Settings → Integrations (ADR-029).
func tmdbError(w http.ResponseWriter, d Deps, err error) {
	switch {
	case errors.Is(err, tmdb.ErrDisabled):
		httpx.WriteError(w, http.StatusServiceUnavailable, "tmdb_disabled", "TMDB is not configured: set the key in Settings → Integrations")
	case errors.Is(err, tmdb.ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, "movie_not_found", "movie not found on TMDB")
	default:
		d.Logger.Warn("TMDB", "error", err)
		httpx.WriteError(w, http.StatusBadGateway, "tmdb_failed", "failed to query TMDB")
	}
}

// wishlistAddRequest is the body of POST /wishlist. Only the TMDB id is required: the record
// (title, year, poster, date) comes from TMDB itself at the moment of the addition (ADR-049).
// Absent `criteria` = the Cluster default; given (even {}) it replaces it. `watch_only` is
// the "tell me about other releases" of a movie already in the Cluster: the item is born
// WATCHING with the notice on, with nothing to download.
type wishlistAddRequest struct {
	TMDBID        int                `json:"tmdb_id"`
	Criteria      *wishlist.Criteria `json:"criteria"`
	WatchReleases bool               `json:"watch_releases"`
	WatchOnly     bool               `json:"watch_only"`
}

// wishlistLabel is the movie for the audit trail (ADR-025): "Title (year)" when the item has a
// year — two movies with the same name are not confused in the trail.
func wishlistLabel(it wishlist.Item) string {
	if it.Year != nil && *it.Year > 0 {
		return it.Title + " (" + strconv.Itoa(*it.Year) + ")"
	}
	return it.Title
}

func handleListWishlist(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f := wishlist.ListFilter{
			Status:       r.URL.Query().Get("status"),
			WatchingOnly: r.URL.Query().Get("watching") == "true",
		}
		items, err := d.Wishlist.List(r.Context(), f)
		if err != nil {
			wishlistError(w, d, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": items})
	}
}

func handleGetWishlistItem(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		it, err := d.Wishlist.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			wishlistError(w, d, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, it)
	}
}

// handleAddWishlistItem fetches the movie's record from TMDB and stores it: WAITING (or
// WATCHING with watch_only). A CANCELLED item of the same movie is reactivated on the same
// row — 200 instead of 201, because nothing was created.
func handleAddWishlistItem(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := httpx.OperatorFromContext(r.Context())
		if !ok {
			httpx.WriteError(w, http.StatusUnauthorized, "unauthorized", "not authenticated")
			return
		}
		var req wishlistAddRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_body", "invalid body")
			return
		}
		if req.TMDBID <= 0 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "tmdb_id is required")
			return
		}
		movie, err := d.TMDB.Movie(r.Context(), tmdbLanguage(d), req.TMDBID)
		if err != nil {
			tmdbError(w, d, err)
			return
		}
		it, created, err := d.Wishlist.Add(r.Context(), wishlist.AddInput{
			TMDBID:        movie.TMDBID,
			Title:         movie.Title,
			OriginalTitle: movie.OriginalTitle,
			Year:          movie.Year,
			PosterURL:     movie.PosterURL,
			ReleaseDate:   movie.ReleaseDate,
			Criteria:      req.Criteria,
			WatchReleases: req.WatchReleases,
			WatchOnly:     req.WatchOnly,
		}, user.ID)
		if err != nil {
			wishlistError(w, d, err)
			return
		}
		label := wishlistLabel(it)
		params := map[string]any{"movie": label}
		status := http.StatusCreated
		if !created {
			status = http.StatusOK
		}
		switch {
		case req.WatchOnly:
			httpx.SetAudit(r.Context(), "wishlist_watched", params, "Started watching the releases of "+label)
		case !created:
			httpx.SetAudit(r.Context(), "wishlist_reactivated", params, "Reactivated "+label+" on the wishlist")
		default:
			httpx.SetAudit(r.Context(), "wishlist_added", params, "Added "+label+" to the wishlist")
		}
		triggerWishlistCheck(d, it.ID)
		httpx.WriteJSON(w, status, it)
	}
}

// wishlistUpdateRequest is the patch of PUT /wishlist/{id}: an absent (nil) field is not
// touched. Status, monitoring and criteria are the only editable ones — the movie's record is
// the snapshot of the moment it was added (ADR-049).
type wishlistUpdateRequest struct {
	Criteria      *wishlist.Criteria `json:"criteria"`
	WatchReleases *bool              `json:"watch_releases"`
	Status        *string            `json:"status"`
}

// auditWishlistUpdate describes the edit in the trail (ADR-025) according to what the operator
// actually changed. The status comes from the STORED item (the service normalizes the case),
// not from the body received.
func auditWishlistUpdate(r *http.Request, it wishlist.Item, req wishlistUpdateRequest) {
	ctx, label := r.Context(), wishlistLabel(it)
	params := map[string]any{"movie": label}
	switch {
	case req.Status != nil && it.Status == wishlist.StatusWatching:
		httpx.SetAudit(ctx, "wishlist_watched", params, "Started watching "+label+" on the wishlist")
	case req.Status != nil && it.Status == wishlist.StatusWaiting:
		httpx.SetAudit(ctx, "wishlist_reactivated", params, "Reactivated "+label+" on the wishlist")
	default:
		// Cancelling, turning the notice on or off and editing the criteria.
		httpx.SetAudit(ctx, "wishlist_updated", params, "Updated "+label+" on the wishlist")
	}
}

func handleUpdateWishlistItem(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req wishlistUpdateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_body", "invalid body")
			return
		}
		id := r.PathValue("id")
		// Reads the previous state to know whether the edit took the item to WAITING, turned
		// the notice on or changed the criteria of a WAITING one (cases that ask for an
		// immediate check).
		prev, prevErr := d.Wishlist.Get(r.Context(), id)
		it, err := d.Wishlist.Update(r.Context(), id, wishlist.UpdateInput{
			Criteria:      req.Criteria,
			WatchReleases: req.WatchReleases,
			Status:        req.Status,
		})
		if err != nil {
			wishlistError(w, d, err)
			return
		}
		if prevErr == nil {
			movedToWaiting := prev.Status != wishlist.StatusWaiting && it.Status == wishlist.StatusWaiting
			watchTurnedOn := !prev.WatchReleases && it.WatchReleases
			criteriaChangedWaiting := it.Status == wishlist.StatusWaiting && req.Criteria != nil &&
				!reflect.DeepEqual(prev.Criteria.Normalize(), it.Criteria.Normalize())
			if movedToWaiting || watchTurnedOn || criteriaChangedWaiting {
				triggerWishlistCheck(d, it.ID)
			}
		}
		auditWishlistUpdate(r, it, req)
		httpx.WriteJSON(w, http.StatusOK, it)
	}
}

func handleDeleteWishlistItem(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Reads the title before removing so the audit trail can say what.
		it, err := d.Wishlist.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			wishlistError(w, d, err)
			return
		}
		if err := d.Wishlist.Delete(r.Context(), r.PathValue("id")); err != nil {
			wishlistError(w, d, err)
			return
		}
		label := wishlistLabel(it)
		httpx.SetAudit(r.Context(), "wishlist_removed", map[string]any{"movie": label}, "Removed "+label+" from the wishlist")
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

// tmdbLanguage is the language of the movie titles: the cluster's notification language
// (notify.language), read on every call, because the stored title is what the notifications
// carry.
func tmdbLanguage(d Deps) string {
	if d.Settings == nil {
		return "en"
	}
	return d.Settings.String("notify.language")
}

// tmdbRegion reads the wishlist.tmdb_region tunable (ADR-023) on every call: empty = no
// region filter (the client simply does not send the parameter).
func tmdbRegion(d Deps) string {
	if d.Settings == nil {
		return ""
	}
	return d.Settings.String("wishlist.tmdb_region")
}

// pageParam reads the requested page (?page=), minimum 1.
func pageParam(r *http.Request) int {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	return page
}

// wishlistMovieRef is the item summary that annotates a movie of the TMDB listings: the
// Portal only needs to know who is already on the list and in which state.
type wishlistMovieRef struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	WatchReleases bool   `json:"watch_releases"`
}

// wishlistAnnotatedMovie is a TMDB movie plus its wishlist item — null when the movie is not
// on the list. The fields of tmdb.Movie come out flattened in the JSON.
type wishlistAnnotatedMovie struct {
	tmdb.Movie
	Wishlist *wishlistMovieRef `json:"wishlist"`
}

// writeWishlistPage answers the TMDB page annotated with the wishlist: ONE ByTMDB query per
// page (not one per movie), the common path of the three listings.
func writeWishlistPage(w http.ResponseWriter, r *http.Request, d Deps, p tmdb.MoviePage) {
	ids := make([]int, 0, len(p.Movies))
	for _, m := range p.Movies {
		ids = append(ids, m.TMDBID)
	}
	items, err := d.Wishlist.ByTMDB(r.Context(), ids)
	if err != nil {
		wishlistError(w, d, err)
		return
	}
	movies := make([]wishlistAnnotatedMovie, 0, len(p.Movies))
	for _, m := range p.Movies {
		am := wishlistAnnotatedMovie{Movie: m}
		if it, ok := items[m.TMDBID]; ok {
			am.Wishlist = &wishlistMovieRef{ID: it.ID, Status: it.Status, WatchReleases: it.WatchReleases}
		}
		movies = append(movies, am)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"movies": movies, "page": p.Page, "total_pages": p.TotalPages})
}

// handleWishlistUpcoming lists TMDB's announced releases ("Coming soon" tab).
func handleWishlistUpcoming(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := d.TMDB.Upcoming(r.Context(), tmdbLanguage(d), tmdbRegion(d), pageParam(r))
		if err != nil {
			tmdbError(w, d, err)
			return
		}
		writeWishlistPage(w, r, d, p)
	}
}

// handleWishlistNowPlaying lists the movies in theaters on TMDB ("In theaters" tab).
func handleWishlistNowPlaying(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := d.TMDB.NowPlaying(r.Context(), tmdbLanguage(d), tmdbRegion(d), pageParam(r))
		if err != nil {
			tmdbError(w, d, err)
			return
		}
		writeWishlistPage(w, r, d, p)
	}
}

// handleWishlistSearch searches movies on TMDB by title ("Search" tab). Year and page are
// optional; without a query the client returns an empty page without going to the network.
func handleWishlistSearch(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		year, _ := strconv.Atoi(q.Get("year"))
		p, err := d.TMDB.SearchMovies(r.Context(), tmdbLanguage(d), q.Get("q"), year, pageParam(r))
		if err != nil {
			tmdbError(w, d, err)
			return
		}
		writeWishlistPage(w, r, d, p)
	}
}
