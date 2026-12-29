package wishlist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNotFound: item that does not exist, was removed, or a malformed id.
	ErrNotFound = errors.New("wishlist item not found")
	// ErrDuplicate: the movie (TMDB id) already has a live item on the Cluster's list.
	ErrDuplicate = errors.New("this movie is already on the wishlist")
	// ErrInvalid: incoherent item data (criteria, status, date…). The wrapped message says
	// what; the handler answers 400 with it.
	ErrInvalid = errors.New("invalid wishlist item")
	// ErrInvalidCriteria: the ErrInvalid case where the criteria are what is wrong.
	ErrInvalidCriteria = errors.New("invalid wishlist criteria")
)

// criteriaError marks invalid criteria apart from the other ErrInvalid cases: it has its own
// API code, and its message is just the joined errors.
type criteriaError struct{ err error }

func (e criteriaError) Error() string   { return e.err.Error() }
func (e criteriaError) Unwrap() []error { return []error{ErrInvalid, ErrInvalidCriteria, e.err} }

// Service operates on the wishlist_items table (ADR-049). The list belongs to the Cluster:
// whoever reads sees the same list. Release evaluation (criteria/match/news) stays pure; here
// is only the persistence of the items — querying trackers and downloading is the Worker's
// job, another slice.
type Service struct {
	pool *pgxpool.Pool
	// defaultCriteria returns the JSON of the wishlist.default_criteria tunable, read on EVERY
	// addition (hot-reload, ADR-023) — the default is stored on the new item, not referenced.
	defaultCriteria func() string
}

// NewService creates the wishlist service. nil defaultCriteria = empty default ({}).
func NewService(pool *pgxpool.Pool, defaultCriteria func() string) *Service {
	if defaultCriteria == nil {
		defaultCriteria = func() string { return "{}" }
	}
	return &Service{pool: pool, defaultCriteria: defaultCriteria}
}

// AddInput gathers the movie's record at the time it is added (ADR-049) — the handler builds
// it from TMDB, the source of truth for the id. ReleaseDate is "YYYY-MM-DD" (as TMDB returns
// it); Year 0 and empty strings become NULL. nil Criteria = use the Cluster's default; a given
// Criteria (even empty) replaces the default. WatchOnly is the "tell me about other releases"
// of a movie already in the Cluster: the item is born WATCHING with the notice on, with
// nothing to download.
type AddInput struct {
	TMDBID        int
	Title         string
	OriginalTitle string
	Year          int
	PosterURL     string
	ReleaseDate   string
	Criteria      *Criteria
	WatchReleases bool
	WatchOnly     bool
}

// UpdateInput is a patch: nil pointer = keep the current value. The record (title, year,
// poster, date) is NOT editable — it is the snapshot taken when it was added (ADR-049). The
// GRABBED status is set by the Worker on download; from it the operator can only go back to
// WAITING ("search again"), which undoes the download recorded on the item.
type UpdateInput struct {
	Criteria      *Criteria
	WatchReleases *bool
	Status        *string
}

// ListFilter narrows the listing: empty Status = all; WatchingOnly = only the monitored ones
// (the Portal's "Watching" tab).
type ListFilter struct {
	Status       string
	WatchingOnly bool
}

// itemColumns is the full projection of a wishlist_items row, in scanItem's order.
const itemColumns = `id::text, media_type, tmdb_id, title, original_title, year, poster_url,
	release_date, status, watch_releases, criteria, torrent_id::text, grabbed_tracker_id::text,
	grabbed_release_id, grabbed_release_name, grabbed_size_bytes, grabbed_at, last_checked_at,
	last_result, last_detail, last_reason, last_params, created_by::text, created_at, updated_at, deleted_at`

// scanItem reads a row (pgx.Row or pgx.Rows) into an Item. The criteria jsonb is decoded
// separately so a JSON error does not become a generic scan error.
func scanItem(row pgx.Row) (Item, error) {
	var it Item
	var criteriaJSON []byte
	err := row.Scan(&it.ID, &it.MediaType, &it.TMDBID, &it.Title, &it.OriginalTitle, &it.Year,
		&it.PosterURL, &it.ReleaseDate, &it.Status, &it.WatchReleases, &criteriaJSON,
		&it.TorrentID, &it.GrabbedTrackerID, &it.GrabbedReleaseID, &it.GrabbedReleaseName,
		&it.GrabbedSizeBytes, &it.GrabbedAt, &it.LastCheckedAt, &it.LastResult, &it.LastDetail,
		&it.LastReason, &it.LastParams,
		&it.CreatedBy, &it.CreatedAt, &it.UpdatedAt, &it.DeletedAt)
	if err != nil {
		return Item{}, err
	}
	if err := json.Unmarshal(criteriaJSON, &it.Criteria); err != nil {
		return Item{}, fmt.Errorf("criteria of item %s: %w", it.ID, err)
	}
	return it, nil
}

// criteriaFor resolves the criteria of a new item: the given ones or, without them, the
// Cluster's default. The default is read on every addition and STORED on the item — changing
// the tunable later does not change items already created (ADR-049). A default that is not
// valid JSON is an operator error (400), not a default silently ignored.
func (s *Service) criteriaFor(in *Criteria) (Criteria, error) {
	var c Criteria
	if in != nil {
		c = *in
	} else if raw := strings.TrimSpace(s.defaultCriteria()); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return Criteria{}, criteriaError{fmt.Errorf("the Cluster default (wishlist.default_criteria) is not valid JSON: %w", err)}
		}
	}
	c = c.Normalize()
	if err := c.Validate(); err != nil {
		return Criteria{}, criteriaError{err}
	}
	return c, nil
}

// Add puts a movie on the Cluster's list, born WAITING — or WATCHING with the notice on, when
// WatchOnly (the movie is already in the Cluster by another path, nothing to download). The
// TMDB id is unique among live items (partial index of 00051): a live one in any status but
// CANCELLED is ErrDuplicate, also in the race between two clicks; a CANCELLED one is
// reactivated ON THE SAME row, with new record and criteria, the last check reset and the
// release/baseline history cleared in the same transaction. The returned bool says whether it
// was created (false = reactivation).
func (s *Service) Add(ctx context.Context, in AddInput, createdBy string) (Item, bool, error) {
	title := strings.TrimSpace(in.Title)
	if in.TMDBID <= 0 || title == "" {
		return Item{}, false, fmt.Errorf("%w: tmdb_id and title are required", ErrInvalid)
	}
	var releaseDate *time.Time
	if d := strings.TrimSpace(in.ReleaseDate); d != "" {
		parsed, err := time.Parse("2006-01-02", d)
		if err != nil {
			return Item{}, false, fmt.Errorf("%w: invalid release date: %q", ErrInvalid, d)
		}
		releaseDate = &parsed
	}
	criteria, err := s.criteriaFor(in.Criteria)
	if err != nil {
		return Item{}, false, err
	}
	criteriaJSON, err := json.Marshal(criteria)
	if err != nil {
		return Item{}, false, fmt.Errorf("adding wishlist item: %w", err)
	}
	var year *int
	if in.Year > 0 {
		year = &in.Year
	}
	status, watch := StatusWaiting, in.WatchReleases
	if in.WatchOnly {
		status, watch = StatusWatching, true
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Item{}, false, fmt.Errorf("adding wishlist item: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Reactivate the cancelled one and insert the new one in the SAME transaction: in the race
	// between two clicks, the second UPDATE no longer sees CANCELLED and the INSERT hits the
	// unique index.
	it, err := scanItem(tx.QueryRow(ctx, `
		UPDATE wishlist_items
		   SET status = $2, watch_releases = $3, criteria = $4::jsonb,
		       title = $5, original_title = NULLIF($6, ''), year = $7,
		       poster_url = NULLIF($8, ''), release_date = $9,
		       last_checked_at = NULL, last_result = NULL, last_detail = NULL, last_reason = NULL, last_params = NULL, updated_at = now()
		 WHERE media_type = 'movie' AND tmdb_id = $1 AND deleted_at IS NULL AND status = 'CANCELLED'
		RETURNING `+itemColumns,
		in.TMDBID, status, watch, criteriaJSON, title, strings.TrimSpace(in.OriginalTitle),
		year, strings.TrimSpace(in.PosterURL), releaseDate))
	if err == nil {
		// Reactivating a cancelled item resets the history and baselines in the SAME
		// transaction: whatever came out while the item was cancelled is not news — the Worker
		// rebuilds the baseline silently if monitoring is on.
		if _, err := tx.Exec(ctx, `DELETE FROM wishlist_releases WHERE item_id = $1`, it.ID); err != nil {
			return Item{}, false, fmt.Errorf("adding wishlist item: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM wishlist_baselines WHERE item_id = $1`, it.ID); err != nil {
			return Item{}, false, fmt.Errorf("adding wishlist item: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return Item{}, false, fmt.Errorf("adding wishlist item: %w", err)
		}
		return it, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Item{}, false, fmt.Errorf("adding wishlist item: %w", err)
	}
	it, err = scanItem(tx.QueryRow(ctx, `
		INSERT INTO wishlist_items
		    (tmdb_id, title, original_title, year, poster_url, release_date, status, watch_releases, criteria, created_by)
		VALUES ($1, $2, NULLIF($3, ''), $4, NULLIF($5, ''), $6, $7, $8, $9::jsonb, NULLIF($10, '')::uuid)
		RETURNING `+itemColumns,
		in.TMDBID, title, strings.TrimSpace(in.OriginalTitle), year, strings.TrimSpace(in.PosterURL),
		releaseDate, status, watch, criteriaJSON, createdBy))
	if isUniqueViolation(err) {
		return Item{}, false, ErrDuplicate
	}
	if err != nil {
		return Item{}, false, fmt.Errorf("adding wishlist item: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Item{}, false, fmt.Errorf("adding wishlist item: %w", err)
	}
	return it, true, nil
}

// Update applies the patch over the locked row (FOR UPDATE). Operator transitions: WAITING,
// WATCHING and CANCELLED among themselves, and GRABBED→WAITING ("search again", which undoes
// the download recorded on the item); GRABBED goes neither to WATCHING nor to CANCELLED. The
// status/monitoring pair is consistent with the CHECKs of 00051 — WATCHING always monitors,
// CANCELLED never — and turning off the notice of a watch-only item cancels it: without the
// notice it has no reason to exist. Different criteria reset the last check — showing the old
// reason would be a lie. Going back to following a movie that was not followed (neither
// waiting nor monitored) resets the release history and baselines: the Worker rebuilds the
// baseline silently on the next check — nothing that showed up in between turns into a flood
// of notices.
func (s *Service) Update(ctx context.Context, id string, in UpdateInput) (Item, error) {
	if !validUUID(id) {
		return Item{}, ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Item{}, fmt.Errorf("editing wishlist item: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status string
	var watch bool
	var criteriaJSON []byte
	err = tx.QueryRow(ctx, `
		SELECT status, watch_releases, criteria FROM wishlist_items
		 WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, id).Scan(&status, &watch, &criteriaJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, fmt.Errorf("editing wishlist item: %w", err)
	}

	prevStatus := status
	prevWatch := watch
	if in.Status != nil {
		next := strings.ToUpper(strings.TrimSpace(*in.Status))
		switch next {
		case StatusWaiting, StatusWatching, StatusCancelled:
		default:
			return Item{}, fmt.Errorf("%w: status %q is not editable (use WAITING, WATCHING or CANCELLED)", ErrInvalid, *in.Status)
		}
		// From GRABBED one can only go back to WAITING ("search again"); asking for the SAME
		// status the item is already in is not an error — nothing changes.
		if status == StatusGrabbed && next != StatusWaiting {
			return Item{}, fmt.Errorf("%w: cannot change an item from %s to %s", ErrInvalid, status, next)
		}
		status = next
	}
	if in.WatchReleases != nil {
		if *in.WatchReleases && status == StatusCancelled {
			return Item{}, fmt.Errorf("%w: a cancelled item does not monitor; reactivate it (WAITING) before turning the notice on", ErrInvalid)
		}
		if !*in.WatchReleases && status == StatusWatching {
			if in.Status != nil {
				return Item{}, fmt.Errorf("%w: a WATCHING item always monitors; to turn the notice off, cancel it or go back to WAITING", ErrInvalid)
			}
			// Without the notice a watch-only item has no reason to exist: turning it off
			// cancels.
			status = StatusCancelled
		}
		watch = *in.WatchReleases
	}
	switch status {
	case StatusWatching:
		watch = true
	case StatusCancelled:
		watch = false
	}

	current := Criteria{}
	if err := json.Unmarshal(criteriaJSON, &current); err != nil {
		return Item{}, fmt.Errorf("editing wishlist item: %w", err)
	}
	criteria := current
	criteriaChanged := false
	if in.Criteria != nil {
		criteria = in.Criteria.Normalize()
		if err := criteria.Validate(); err != nil {
			return Item{}, criteriaError{err}
		}
		criteriaChanged = !reflect.DeepEqual(current.Normalize(), criteria)
	}
	newJSON, err := json.Marshal(criteria)
	if err != nil {
		return Item{}, fmt.Errorf("editing wishlist item: %w", err)
	}
	set := `status = $2, watch_releases = $3, criteria = $4::jsonb, updated_at = now()`
	clearGrabbed := prevStatus == StatusGrabbed && status == StatusWaiting
	if clearGrabbed {
		set += `, torrent_id = NULL, grabbed_tracker_id = NULL, grabbed_release_id = NULL,
			grabbed_release_name = NULL, grabbed_size_bytes = NULL, grabbed_at = NULL`
	}
	// New criteria (or an undone download) invalidate the last check: showing the old reason
	// would be a lie; the next check evaluates again.
	if clearGrabbed || criteriaChanged {
		set += `, last_checked_at = NULL, last_result = NULL, last_detail = NULL, last_reason = NULL, last_params = NULL`
	}
	it, err := scanItem(tx.QueryRow(ctx, `
		UPDATE wishlist_items SET `+set+`
		 WHERE id = $1 AND deleted_at IS NULL
		RETURNING `+itemColumns, id, status, watch, newJSON))
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, fmt.Errorf("editing wishlist item: %w", err)
	}
	// Going back to following resets history and baselines in the SAME transaction: the
	// catalog piled up while nobody was looking is not news — the Worker rebuilds the baseline
	// silently on the next check.
	acompanhava := prevWatch || prevStatus == StatusWaiting
	if !acompanhava && (watch || status == StatusWaiting) {
		if _, err := tx.Exec(ctx, `DELETE FROM wishlist_releases WHERE item_id = $1`, id); err != nil {
			return Item{}, fmt.Errorf("editing wishlist item: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM wishlist_baselines WHERE item_id = $1`, id); err != nil {
			return Item{}, fmt.Errorf("editing wishlist item: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Item{}, fmt.Errorf("editing wishlist item: %w", err)
	}
	return it, nil
}

// Get returns a live item. A malformed id is ErrNotFound before reaching Postgres (an invalid
// uuid cast would be a database error, not "not found").
func (s *Service) Get(ctx context.Context, id string) (Item, error) {
	if !validUUID(id) {
		return Item{}, ErrNotFound
	}
	it, err := scanItem(s.pool.QueryRow(ctx,
		`SELECT `+itemColumns+` FROM wishlist_items WHERE id = $1 AND deleted_at IS NULL`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, fmt.Errorf("reading wishlist item: %w", err)
	}
	return it, nil
}

// List returns the Cluster's live items, newest first. Empty Status = all; WatchingOnly
// narrows to the monitored ones ("Watching" tab). A status outside the known set is ErrInvalid
// — not an empty list that looks like "there are no items".
func (s *Service) List(ctx context.Context, f ListFilter) ([]Item, error) {
	status := strings.ToUpper(strings.TrimSpace(f.Status))
	switch status {
	case "", StatusWaiting, StatusGrabbed, StatusWatching, StatusCancelled:
	default:
		return nil, fmt.Errorf("%w: unknown status %q", ErrInvalid, f.Status)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+itemColumns+` FROM wishlist_items
		  WHERE deleted_at IS NULL
		    AND ($1 = '' OR status = $1)
		    AND (NOT $2 OR watch_releases)
		  ORDER BY created_at DESC, id ASC`, status, f.WatchingOnly)
	if err != nil {
		return nil, fmt.Errorf("listing wishlist: %w", err)
	}
	defer rows.Close()
	out := []Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("listing wishlist: %w", err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing wishlist: %w", err)
	}
	return out, nil
}

// ByTMDB returns the live items indexed by TMDB id — ONE query for the whole page of the
// listings (Upcoming/Now playing/Search), which annotate each movie with its item. An empty
// list returns an empty map without going to the database.
func (s *Service) ByTMDB(ctx context.Context, ids []int) (map[int]Item, error) {
	out := map[int]Item{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+itemColumns+` FROM wishlist_items WHERE tmdb_id = ANY($1) AND deleted_at IS NULL`, ids)
	if err != nil {
		return nil, fmt.Errorf("looking up wishlist items by TMDB: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("looking up wishlist items by TMDB: %w", err)
		}
		out[it.TMDBID] = it
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("looking up wishlist items by TMDB: %w", err)
	}
	return out, nil
}

// Delete soft-deletes the item: it leaves the list and frees the TMDB id for a new addition
// (the unique index is partial over deleted_at IS NULL). The release history and the baselines
// go along in the same transaction: a soft delete does not fire ON DELETE CASCADE, and leaving
// them would be orphan junk forever.
func (s *Service) Delete(ctx context.Context, id string) error {
	if !validUUID(id) {
		return ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("removing wishlist item: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		UPDATE wishlist_items SET deleted_at = now(), updated_at = now()
		 WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("removing wishlist item: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx, `DELETE FROM wishlist_releases WHERE item_id = $1`, id); err != nil {
		return fmt.Errorf("removing wishlist item: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM wishlist_baselines WHERE item_id = $1`, id); err != nil {
		return fmt.Errorf("removing wishlist item: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("removing wishlist item: %w", err)
	}
	return nil
}

// Grab is the download the Worker records on the item: which release, from which tracker, and
// the torrent that entered the Cluster. Detail is the English fallback (last_detail). An empty
// TorrentID stores NULL — the Cluster may already have the release (duplicate) without the id
// being resolved.
type Grab struct {
	TorrentID   string
	TrackerID   string
	ReleaseID   string
	ReleaseName string
	SizeBytes   int64
	Reason      string // CheckGrabbed or CheckAlreadyInCluster
	Params      map[string]any
	Detail      string
}

// Due returns the items to check: live, waiting for a download (WAITING) or monitored. The
// never checked come first (NULLS FIRST), then the longest unchecked — the cycle's queue
// (ADR-049). limit 0 = no cap.
func (s *Service) Due(ctx context.Context, limit int) ([]Item, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+itemColumns+` FROM wishlist_items
		  WHERE deleted_at IS NULL
		    AND (status = 'WAITING' OR watch_releases)
		  ORDER BY last_checked_at NULLS FIRST, created_at
		  LIMIT NULLIF($1::int, 0)`, limit)
	if err != nil {
		return nil, fmt.Errorf("listing wishlist items to check: %w", err)
	}
	defer rows.Close()
	out := []Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("listing wishlist items to check: %w", err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing wishlist items to check: %w", err)
	}
	return out, nil
}

// MarkChecked records the check's outcome (short codes, their data and the English fallback).
// It does not change the status: what turns it GRABBED is MarkGrabbed.
func (s *Service) MarkChecked(ctx context.Context, id string, c Check) error {
	if _, err := s.pool.Exec(ctx,
		`UPDATE wishlist_items SET last_checked_at = now(), last_result = $2, last_detail = $3,
		        last_reason = $4, last_params = $5::jsonb
		  WHERE id = $1 AND deleted_at IS NULL`, id, c.Result, c.Detail, c.Reason, paramsJSON(c.Params)); err != nil {
		return fmt.Errorf("recording the check of the wishlist item: %w", err)
	}
	return nil
}

// Touch advances last_checked_at without touching last_result or last_detail. It is called at
// the end of the check of items that did not go through the download branch (WATCHING or
// monitored GRABBED): it sends the item to the back of the cycle's queue without overwriting
// the recorded outcome (on a GRABBED one, what was downloaded).
func (s *Service) Touch(ctx context.Context, id string) error {
	if _, err := s.pool.Exec(ctx,
		`UPDATE wishlist_items SET last_checked_at = now()
		  WHERE id = $1 AND deleted_at IS NULL`, id); err != nil {
		return fmt.Errorf("rotating the wishlist item in the queue: %w", err)
	}
	return nil
}

// MarkGrabbed records the download and turns the item GRABBED — ONLY if it is still WAITING
// and live. The bool says whether the row changed: false means the operator cancelled (or
// another check downloaded) between choosing the release and this record, and then there is
// nothing to announce. It is the second protection against downloading twice (the first is the
// item lock).
func (s *Service) MarkGrabbed(ctx context.Context, id string, g Grab) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE wishlist_items
		    SET status = 'GRABBED', torrent_id = NULLIF($2::text, '')::uuid,
		        grabbed_tracker_id = NULLIF($3::text, '')::uuid, grabbed_release_id = $4,
		        grabbed_release_name = $5, grabbed_size_bytes = NULLIF($6::bigint, 0),
		        grabbed_at = now(), last_checked_at = now(), last_result = 'grabbed', last_detail = $7,
		        last_reason = $8, last_params = $9::jsonb
		  WHERE id = $1 AND status = 'WAITING' AND deleted_at IS NULL`,
		id, g.TorrentID, g.TrackerID, g.ReleaseID, g.ReleaseName, g.SizeBytes, g.Detail,
		g.Reason, paramsJSON(g.Params))
	if err != nil {
		return false, fmt.Errorf("recording the download of the wishlist item: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// Seen returns the item's already seen releases (the history that separates new from known).
func (s *Service) Seen(ctx context.Context, itemID string) ([]SeenRelease, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT item_id::text, tracker_id::text, release_id, name, size_bytes, first_seen_at, notified_at
		   FROM wishlist_releases WHERE item_id = $1
		  ORDER BY tracker_id, release_id`, itemID)
	if err != nil {
		return nil, fmt.Errorf("reading seen releases of the wishlist item: %w", err)
	}
	defer rows.Close()
	out := []SeenRelease{}
	for rows.Next() {
		var r SeenRelease
		if err := rows.Scan(&r.ItemID, &r.TrackerID, &r.ReleaseID, &r.Name, &r.SizeBytes,
			&r.FirstSeenAt, &r.NotifiedAt); err != nil {
			return nil, fmt.Errorf("reading seen releases of the wishlist item: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading seen releases of the wishlist item: %w", err)
	}
	return out, nil
}

// Baselined returns the ids of the trackers that already have a baseline for the item. A
// tracker outside it comes in silently on the first COMPLETE listing (ADR-049) — a partial
// listing does not settle a baseline, or what was left out would come back as "new".
func (s *Service) Baselined(ctx context.Context, itemID string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tracker_id::text FROM wishlist_baselines WHERE item_id = $1`, itemID)
	if err != nil {
		return nil, fmt.Errorf("reading baselines of the wishlist item: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("reading baselines of the wishlist item: %w", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading baselines of the wishlist item: %w", err)
	}
	return out, nil
}

// RecordSeen records releases as known for the item. notified=true stamps notified_at (there
// was a notice or a download); false is the baseline — the catalog the tracker already had,
// recorded silently. When a release is already in the table, first_seen_at/name/size are kept;
// with notified=true it fills notified_at only if still null (never erases or overwrites a
// filled one), and with notified=false it changes nothing.
func (s *Service) RecordSeen(ctx context.Context, itemID string, rels []Release, notified bool) error {
	if len(rels) == 0 {
		return nil
	}
	// The catalog may repeat the pair (overlapping pages); without the cut, the same release
	// would go twice in the same command.
	trackers := make([]string, 0, len(rels))
	ids := make([]string, 0, len(rels))
	names := make([]string, 0, len(rels))
	sizes := make([]int64, 0, len(rels))
	uniq := make(map[string]bool, len(rels))
	for _, r := range rels {
		k := r.TrackerID + "/" + r.ID
		if uniq[k] {
			continue
		}
		uniq[k] = true
		trackers = append(trackers, r.TrackerID)
		ids = append(ids, r.ID)
		names = append(names, r.Name)
		sizes = append(sizes, r.SizeBytes)
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO wishlist_releases (item_id, tracker_id, release_id, name, size_bytes, notified_at)
		 SELECT $1::uuid, u.tracker_id::uuid, u.release_id, u.rel_name, NULLIF(u.rel_size, 0),
		        CASE WHEN $2::boolean THEN now() END
		   FROM unnest($3::text[], $4::text[], $5::text[], $6::bigint[])
		        AS u(tracker_id, release_id, rel_name, rel_size)
		 ON CONFLICT (item_id, tracker_id, release_id) DO UPDATE
		    SET notified_at = COALESCE(wishlist_releases.notified_at, EXCLUDED.notified_at)
		  WHERE wishlist_releases.notified_at IS NULL AND EXCLUDED.notified_at IS NOT NULL`,
		itemID, notified, trackers, ids, names, sizes); err != nil {
		return fmt.Errorf("recording seen releases of the wishlist item: %w", err)
	}
	return nil
}

// SetBaseline marks that this tracker's catalog was recorded as known for the item — only a
// COMPLETE listing settles the baseline (ADR-049). Only from here on does a release of it
// generate a notice.
func (s *Service) SetBaseline(ctx context.Context, itemID, trackerID string) error {
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO wishlist_baselines (item_id, tracker_id) VALUES ($1, $2)
		 ON CONFLICT DO NOTHING`, itemID, trackerID); err != nil {
		return fmt.Errorf("recording the baseline of the wishlist item: %w", err)
	}
	return nil
}

// paramsJSON encodes last_params; no data is NULL, not "{}". The values are strings, numbers
// and lists, which always marshal.
func paramsJSON(p map[string]any) []byte {
	if len(p) == 0 {
		return nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil
	}
	return b
}

// isUniqueViolation tells whether err is a Postgres unique violation (23505) — here, the
// partial index uk_wishlist_items_media (the same movie twice).
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// validUUID stops what does not look like a UUID before it reaches Postgres: a malformed {id}
// in the URL would be a cast error (500), and the right answer is "not found". Same rule as
// the tracker.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return false
			}
		case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
		default:
			return false
		}
	}
	return true
}
