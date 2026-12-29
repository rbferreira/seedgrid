// The Wishlist Worker (ADR-049): each cycle it queries the trackers' catalogs for the movies
// on the list, evaluates the releases against the item's criteria and downloads the SMALLEST
// one that matches — through the Cluster's normal path (Adder: Scheduler, guards, admission),
// with no shortcut. The dependencies are small interfaces of this package: the core is
// testable without a network, and the concrete types (unit3d, torrent.Service,
// Feed/notification) are adapted in main.
package wishlist

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rbferreira/seedgrid/control-plane/internal/settings"
	"github.com/rbferreira/seedgrid/control-plane/internal/torrentfile"
	"github.com/rbferreira/seedgrid/control-plane/internal/unit3d"
)

const (
	// maxGrabAttempts: how many releases the cycle tries to download for an item before giving
	// up until the next cycle (tracker refusing the .torrent, timeout, invalid .torrent).
	maxGrabAttempts = 3
	// maxNewsPerItem: cap of individual new release notices per item and per cycle. Above it
	// goes ONE summary with the count — the Feed must not become a catalog dump.
	maxNewsPerItem = 5
	// otherVersionTTL: how long, in memory, a refusal because another version of the movie is
	// in the Cluster holds. After it, the Worker tries the release again in case the operator
	// removed the other version.
	otherVersionTTL = 24 * time.Hour
	// grabPersistTimeout: own deadline of the writes and the announcement right after AddOK,
	// detached from the caller's deadline so the record is not lost if the context expires.
	grabPersistTimeout = 10 * time.Second
	// queueCap: cap of the queue of immediate checks asked by the API (Enqueue). A request
	// with a full queue is dropped — the periodic Sweep picks the item up anyway.
	queueCap = 64
	// checkItemTimeout: deadline of an immediate check, from start to end of the item.
	checkItemTimeout = 2 * time.Minute
)

// Catalog queries a tracker's catalog by TMDB id (every page up to the cap).
type Catalog interface {
	// Trackers returns the live trackers with an API configured.
	Trackers(ctx context.Context) ([]TrackerRef, error)
	// Releases queries the catalog by TMDB id. complete is false when it stopped at the page
	// cap with more to come or when the site ignored the filter.
	Releases(ctx context.Context, tr TrackerRef, tmdbID, maxPages int, pause time.Duration) (rels []Release, complete bool, err error)
	// Latest reads the first page of the unfiltered catalog: the site's most recent releases.
	Latest(ctx context.Context, tr TrackerRef) ([]Release, error)
	// MovieCategoryIDs reads the movie categories of the site profile. known is false (without
	// error) when the profile does not say.
	MovieCategoryIDs(ctx context.Context, tr TrackerRef) (ids []int, known bool, err error)
	// FetchTorrent downloads the .torrent using r.DownloadLink or, when empty, fetches by id.
	FetchTorrent(ctx context.Context, tr TrackerRef, r Release) ([]byte, error)
}

// TrackerRef is the tracker as the Worker knows it: id and name. The secret (api_url, token)
// stays in the adapter — no credential crosses this package.
type TrackerRef struct{ ID, Name string }

// AddOutcome is the domain outcome of putting a .torrent in the Cluster, without leaking types
// of the torrent/scheduler packages into the wishlist core.
type AddOutcome int

const (
	AddOK            AddOutcome = iota // added now
	AddAlreadyHave                     // the Cluster already had exactly this torrent
	AddOtherVersion                    // the Cluster has another version of the movie
	AddClusterFailed                   // no Node, no space, internal error
)

// AddResult sums up the result of adding a .torrent to the Cluster.
type AddResult struct {
	Outcome   AddOutcome
	Reason    string   // AddClusterFailed: CheckNoEligibleNode, CheckNoNodeWithSpace or "" (any other)
	Nodes     []string // CheckNoEligibleNode: the Nodes out because of failed storage
	Versions  []string // AddOtherVersion: the torrent names the Cluster already has
	TorrentID string   // AddOK and AddAlreadyHave (may be "" in AddAlreadyHave if the adapter does not find it)
	Detail    string   // English fallback (AddOtherVersion: the version names; AddClusterFailed: the reason)
}

// Adder puts the .torrent in the Cluster through the normal path (Scheduler, guards,
// admission).
type Adder interface {
	AddFile(ctx context.Context, data []byte) (AddResult, error) // error only for an unexpected failure of the adapter itself
}

// Announcer records in the Feed and notifies.
type Announcer interface {
	Grabbed(ctx context.Context, it Item, r Release, trackerName, torrentID string)
	NewRelease(ctx context.Context, it Item, r Release, trackerName string)
	NewReleasesSummary(ctx context.Context, it Item, count int, trackerNames []string)
	// Refused: the movie is out, but none of these new releases meets the criteria.
	Refused(ctx context.Context, it Item, refused []Rejection, trackerNames []string)
	Orphaned(ctx context.Context, it Item, r Release, trackerName, torrentID string)
}

// relKey identifies a release uniquely across the Cluster's catalogs (the same numeric id
// exists on different trackers).
type relKey struct{ trackerID, releaseID string }

// otherVerEntry keeps the refusal of a release because another version of the movie is already
// in the Cluster. It expires after otherVersionTTL or when the operator edits/reactivates the
// item.
type otherVerEntry struct {
	check         Check
	at            time.Time
	itemUpdatedAt time.Time
}

// Worker checks the Cluster's wishlist. The tunables are read from the catalog every cycle
// (hot-reload, ADR-023), as in the other workers.
type Worker struct {
	svc    *Service
	cat    Catalog
	add    Adder
	ann    Announcer
	logger *slog.Logger
	cfg    *settings.Store
	now    func() time.Time

	mu       sync.Mutex
	inFlight map[string]bool                     // in-memory lock per item id (no transaction spans network I/O)
	otherVer map[string]map[relKey]otherVerEntry // itemID → releases refused because of another version in the Cluster

	queue   chan string     // ids of immediate checks asked by the API, consumed one by one by Run
	queued  map[string]bool // ids that are in the queue now: a repeated request does not enter twice
	recheck map[string]bool // ids asked while the lock was taken: they go back to the queue once when it is released
}

// NewWorker creates the Wishlist Worker.
func NewWorker(svc *Service, cat Catalog, add Adder, ann Announcer, logger *slog.Logger, cfg *settings.Store) *Worker {
	return &Worker{
		svc:      svc,
		cat:      cat,
		add:      add,
		ann:      ann,
		logger:   logger,
		cfg:      cfg,
		now:      time.Now,
		inFlight: map[string]bool{},
		otherVer: map[string]map[relKey]otherVerEntry{},
		queue:    make(chan string, queueCap),
		queued:   map[string]bool{},
		recheck:  map[string]bool{},
	}
}

func (w *Worker) interval() time.Duration { return w.cfg.Duration("wishlist.check_interval") }

func (w *Worker) newsInterval() time.Duration { return w.cfg.Duration("wishlist.news_interval") }

// Enqueue asks for the immediate check of an item without blocking the caller: the API answers
// the operator right away, and the network work is done by the single consumer started by Run.
// The queue is bounded and does not repeat ids — a duplicate request or a full queue is
// dropped, and the periodic Sweep picks the item up on the next cycle. Without Run, the
// request stays in the queue and nothing happens.
func (w *Worker) Enqueue(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.queued[id] {
		w.logger.Debug("wishlist item already in the immediate check queue", "item", id)
		return
	}
	// The send is non blocking, so holding the mutex here blocks nobody.
	select {
	case w.queue <- id:
		w.queued[id] = true
	default:
		w.logger.Debug("wishlist immediate check queue full; request dropped", "item", id)
	}
}

// tryLock tries to take an item's in-memory lock. If another check of the same item is already
// running (e.g. Sweep and the API's CheckItem coinciding), it returns false.
func (w *Worker) tryLock(id string) (func(), bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.inFlight[id] {
		return nil, false
	}
	w.inFlight[id] = true
	return func() {
		w.mu.Lock()
		delete(w.inFlight, id)
		pending := w.recheck[id]
		delete(w.recheck, id)
		w.mu.Unlock()
		// Outside the mutex: Enqueue takes the same mutex. The pending mark is already gone,
		// so the request that arrived with the lock taken goes back to the queue only once.
		if pending {
			w.Enqueue(id)
		}
	}, true
}

// rememberOtherVersion keeps in memory the release refused because another version of the
// movie is in the Cluster, so the same release is not downloaded and tried again every cycle
// during otherVersionTTL.
func (w *Worker) rememberOtherVersion(it Item, r Release, check Check) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.otherVer[it.ID] == nil {
		w.otherVer[it.ID] = map[relKey]otherVerEntry{}
	}
	w.otherVer[it.ID][relKey{r.TrackerID, r.ID}] = otherVerEntry{
		check:         check,
		at:            w.now(),
		itemUpdatedAt: it.UpdatedAt,
	}
}

func (w *Worker) refusedOtherVersion(it Item, r Release) (Check, bool) {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	m := w.otherVer[it.ID]
	if m == nil {
		return Check{}, false
	}
	k := relKey{r.TrackerID, r.ID}
	e, ok := m[k]
	if !ok {
		return Check{}, false
	}
	if now.Sub(e.at) >= otherVersionTTL || !e.itemUpdatedAt.Equal(it.UpdatedAt) {
		delete(m, k)
		if len(m) == 0 {
			delete(w.otherVer, it.ID)
		}
		return Check{}, false
	}
	return e.check, true
}

func (w *Worker) forgetOtherVersion(itemID string) {
	w.mu.Lock()
	delete(w.otherVer, itemID)
	w.mu.Unlock()
}

// pruneOtherVersion removes expired entries of every item so the in-memory map does not grow
// forever with cancelled or removed items.
func (w *Worker) pruneOtherVersion() {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	for itemID, m := range w.otherVer {
		for k, e := range m {
			if now.Sub(e.at) >= otherVersionTTL {
				delete(m, k)
			}
		}
		if len(m) == 0 {
			delete(w.otherVer, itemID)
		}
	}
}

// Run executes both loops until the context is cancelled: the full check (Sweep) and the
// latest releases one (News, ADR-050). beat: heartbeat of the health API (see
// internal/health), same pattern as the other workers.
// shortcut: both loops share one select, so a long full check delays the latest releases;
// split them into goroutines if the list grows past a few hundred movies.
func (w *Worker) Run(ctx context.Context, beat ...func()) {
	interval, newsInterval := w.interval(), w.newsInterval()
	w.logger.Info("wishlist worker started", "interval", interval.String(), "news_interval", newsInterval.String())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	newsTicker := time.NewTicker(newsInterval)
	defer newsTicker.Stop()

	// The immediate check queue (Enqueue) only moves with the Worker running.
	go w.consumeQueue(ctx)

	mark := func() {
		for _, b := range beat {
			if b != nil {
				b()
			}
		}
	}

	w.Sweep(ctx)
	mark()
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("wishlist worker stopped")
			return
		case <-ticker.C:
			w.Sweep(ctx)
		case <-newsTicker.C:
			w.News(ctx)
		}
		mark()
		// Hot-reload of the intervals (ADR-023).
		if cur := w.interval(); cur != interval {
			interval = cur
			ticker.Reset(cur)
			w.logger.Info("wishlist worker interval updated", "interval", cur.String())
		}
		if cur := w.newsInterval(); cur != newsInterval {
			newsInterval = cur
			newsTicker.Reset(cur)
			w.logger.Info("wishlist worker latest releases interval updated", "news_interval", cur.String())
		}
	}
}

// consumeQueue serves the Enqueue requests one by one, in arrival order, with the request
// pause between one item and the next. The context is Run's: stopping the Worker stops the
// queue with it. A single consumer guarantees two immediate checks never run at the same time.
func (w *Worker) consumeQueue(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-w.queue:
			w.mu.Lock()
			delete(w.queued, id)
			w.mu.Unlock()
			w.checkQueued(ctx, id)
			if waitPause(ctx, w.cfg.Duration("wishlist.request_pause")) != nil {
				return
			}
		}
	}
}

// checkQueued runs ONE item of the queue with its own deadline and recover: a panic inside the
// check becomes an error log and does not stop the next item.
func (w *Worker) checkQueued(ctx context.Context, id string) {
	defer func() {
		if r := recover(); r != nil {
			w.logger.Error("panic while checking wishlist item", "item", id, "panic", r)
		}
	}()
	itemCtx, cancel := context.WithTimeout(ctx, checkItemTimeout)
	defer cancel()
	w.CheckItem(itemCtx, id)
}

// noTracker is the outcome of a waiting item when there is no tracker to query.
var noTracker = Check{Result: ResultError, Reason: CheckNoTracker, Detail: "no tracker with an API configured"}

// failed is an error outcome carrying a third party message, which must already be redacted.
func failed(reason, what, detail string) Check {
	return Check{Result: ResultError, Reason: reason, Params: map[string]any{"detail": detail}, Detail: what + ": " + detail}
}

// cycle is the state of one pass: the tracker list (read ONCE), the current tunables, the
// trackers that answered with a rate limit — which leave the REST of the cycle — and the cache
// of each profile's movie categories.
type cycle struct {
	trackers []TrackerRef
	maxPages int
	pause    time.Duration
	limited  map[string]bool
	movieCat map[string]movieCategories
}

type movieCategories struct {
	ids   []int
	known bool
}

func (w *Worker) newCycle(ctx context.Context) (*cycle, error) {
	trs, err := w.cat.Trackers(ctx)
	if err != nil {
		return nil, err
	}
	return &cycle{
		trackers: trs,
		maxPages: w.cfg.Int("wishlist.max_pages"),
		pause:    w.cfg.Duration("wishlist.request_pause"),
		limited:  map[string]bool{},
		movieCat: map[string]movieCategories{},
	}, nil
}

// selected narrows the cycle's trackers by the item's criteria (empty tracker_ids = all of the
// Cluster's).
func (c *cycle) selected(cr Criteria) []TrackerRef {
	if len(cr.TrackerIDs) == 0 {
		return c.trackers
	}
	out := make([]TrackerRef, 0, len(c.trackers))
	for _, tr := range c.trackers {
		if slices.Contains(cr.TrackerIDs, tr.ID) {
			out = append(out, tr)
		}
	}
	return out
}

// tracker returns the reference (id + name) of an id seen in a release.
func (c *cycle) tracker(id string) TrackerRef {
	for _, tr := range c.trackers {
		if tr.ID == id {
			return tr
		}
	}
	return TrackerRef{ID: id}
}

// names lists, without repeats, the trackers the releases came from.
func (c *cycle) names(rels []Release) []string {
	var out []string
	for _, r := range rels {
		if name := c.tracker(r.TrackerID).Name; name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// Sweep runs ONE check cycle: the Due queue, longest unchecked first, up to the item cap.
// Failures are logged, not propagated — an item with an error does not stop the others.
// Exported for the tests.
func (w *Worker) Sweep(ctx context.Context) {
	w.pruneOtherVersion()
	items, err := w.svc.Due(ctx, w.cfg.Int("wishlist.max_items_per_cycle"))
	if err != nil {
		w.logger.Error("listing wishlist items to check", "error", err)
		return
	}
	if len(items) == 0 {
		return
	}
	c, err := w.newCycle(ctx)
	if err != nil {
		w.logger.Error("listing wishlist trackers", "error", redact(err))
		return
	}
	if len(c.trackers) == 0 {
		for _, it := range items {
			func(it Item) {
				unlock, ok := w.tryLock(it.ID)
				if !ok {
					return
				}
				defer unlock()
				if it.Status == StatusWaiting {
					w.mark(ctx, it, noTracker, nil)
				} else {
					w.touch(ctx, it)
				}
			}(it)
		}
		return
	}
	for i, it := range items {
		if ctx.Err() != nil {
			return
		}
		w.withLock(ctx, it.ID, func(it Item) { w.checkItem(ctx, it, c) })
		if i < len(items)-1 {
			// The context error is ignored on purpose: the test at the top of the loop already
			// ends the cycle when the context drops.
			_ = waitPause(ctx, c.pause)
		}
	}
}

// work identifies a movie in a tracker's catalog.
type work struct {
	trackerID string
	tmdbID    int
}

// News reads each tracker's most recent releases and matches them against EVERY waiting or
// monitored item: one query per tracker serves the whole list (ADR-050). It downloads from
// that very list — the per movie search may be cached on the site and not have the release
// yet. It only acts when there is something to download or announce: "no release", the
// baseline and the queue order stay with Sweep, which sees the movie's whole catalog. Exported
// for the tests.
func (w *Worker) News(ctx context.Context) {
	items, err := w.svc.Due(ctx, 0)
	if err != nil {
		w.logger.Error("listing wishlist items for the latest releases", "error", err)
		return
	}
	if len(items) == 0 {
		return
	}
	c, err := w.newCycle(ctx)
	if err != nil {
		w.logger.Error("listing wishlist trackers", "error", redact(err))
		return
	}
	latest := map[work][]Release{}
	for _, tr := range c.trackers {
		rels, err := w.cat.Latest(ctx, tr)
		if err != nil {
			w.logger.Warn("reading the tracker's latest releases", "tracker", tr.Name, "error", redact(err))
			continue
		}
		for _, r := range rels {
			k := work{tr.ID, r.TMDBID}
			latest[k] = append(latest[k], r)
		}
	}
	for _, it := range items {
		if ctx.Err() != nil {
			return
		}
		w.matchNews(ctx, it, latest, c)
	}
}

// matchNews handles ONE item in the latest releases loop. Without a release of the work on the
// page, it neither takes the lock nor goes to the database.
func (w *Worker) matchNews(ctx context.Context, it Item, latest map[work][]Release, c *cycle) {
	var ok []query
	var all []Release
	for _, tr := range c.selected(it.Criteria) {
		rels := latest[work{tr.ID, it.TMDBID}]
		if len(rels) == 0 {
			continue
		}
		ofWork, err := w.filterWork(ctx, it, tr, rels, c)
		if err != nil || len(ofWork) == 0 {
			continue
		}
		ok = append(ok, query{tr: tr, rels: ofWork})
		all = append(all, ofWork...)
	}
	if len(all) == 0 {
		return
	}
	w.withLock(ctx, it.ID, func(it Item) {
		// grab only with a candidate: without one it would record a summary that holds for the
		// page, not for the movie's catalog.
		if it.Status == StatusWaiting {
			if best, _ := Pick(it.Criteria, all); best != nil && !w.grab(ctx, &it, all, c, nil) {
				return
			}
		}
		w.announce(ctx, it, ok, c)
	})
}

// CheckItem checks ONE item now, outside the cycle, honouring the per item in-memory lock
// (ADR-049). The caller is the queue consumer (Enqueue), with a context derived from Run and a
// checkItemTimeout deadline per item.
func (w *Worker) CheckItem(ctx context.Context, id string) {
	unlock, ok := w.tryLock(id)
	if !ok {
		w.logger.Debug("wishlist item already being checked; skipped", "item", id)
		// The request is not lost: when this id's lock is released, it goes back to the queue
		// once.
		w.mu.Lock()
		w.recheck[id] = true
		w.mu.Unlock()
		return
	}
	defer unlock()

	it, err := w.svc.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			w.forgetOtherVersion(id)
		} else {
			w.logger.Error("reading wishlist item to check", "item", id, "error", err)
		}
		return
	}
	if it.Status != StatusWaiting && !it.WatchReleases {
		w.forgetOtherVersion(id)
		return
	}
	c, err := w.newCycle(ctx)
	if err != nil {
		w.logger.Error("listing wishlist trackers", "error", redact(err))
		return
	}
	if len(c.trackers) == 0 {
		if it.Status == StatusWaiting {
			w.mark(ctx, it, noTracker, nil)
		} else {
			w.touch(ctx, it)
		}
		return
	}
	w.checkItem(ctx, it, c)
}

// withLock runs fn over a freshly read item, under its in-memory lock: without the lock,
// another check of the SAME item is running (the cycle and the API's CheckItem may coincide)
// and this one yields — without keeping a database transaction open during network calls.
func (w *Worker) withLock(ctx context.Context, id string, fn func(Item)) {
	unlock, ok := w.tryLock(id)
	if !ok {
		w.logger.Debug("wishlist item already being checked; skipped", "item", id)
		return
	}
	defer unlock()

	// Reread the item under the lock: a Sweep may take minutes between Due and this point, and
	// the operator may have cancelled or edited the criteria meanwhile.
	it, err := w.svc.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			w.forgetOtherVersion(id)
		} else {
			w.logger.Error("reading wishlist item to check", "item", id, "error", err)
		}
		return
	}
	if it.Status != StatusWaiting && !it.WatchReleases {
		w.forgetOtherVersion(id)
		return
	}
	fn(it)
}

// query is what a tracker returned for the item, already narrowed by work and category.
type query struct {
	tr       TrackerRef
	rels     []Release
	complete bool
}

func (w *Worker) checkItem(ctx context.Context, it Item, c *cycle) {
	selected := c.selected(it.Criteria)
	if len(selected) == 0 {
		// The criteria point only to trackers that are not active in the Cluster.
		if it.Status == StatusGrabbed {
			w.touch(ctx, it)
		} else {
			w.mark(ctx, it, Check{Result: ResultError, Reason: CheckTrackersInactive, Detail: "none of the trackers chosen for this movie is active"}, nil)
		}
		return
	}

	var ok []query
	var all []Release
	var unanswered []string
	var lastErr error
	queried := 0
	for _, tr := range selected {
		// A tracker that rate limited is not queried again in this cycle, not even for the
		// next items: insisting would spend the quota we are waiting to refill.
		if c.limited[tr.ID] {
			unanswered = append(unanswered, tr.Name)
			continue
		}
		queried++
		rels, complete, err := w.cat.Releases(ctx, tr, it.TMDBID, c.maxPages, c.pause)
		if err != nil {
			unanswered = append(unanswered, tr.Name)
			lastErr = err
			if errors.Is(err, unit3d.ErrRateLimited) {
				c.limited[tr.ID] = true
				w.logger.Warn("tracker rate limited; out for the rest of the cycle", "tracker", tr.Name)
			} else {
				w.logger.Warn("querying the tracker catalog", "tracker", tr.Name, "item", it.ID, "error", redact(err))
			}
			continue
		}
		ofWork, err := w.filterWork(ctx, it, tr, rels, c)
		if err != nil {
			unanswered = append(unanswered, tr.Name)
			lastErr = err
			continue
		}
		ok = append(ok, query{tr: tr, rels: ofWork, complete: complete})
		all = append(all, ofWork...)
	}
	if queried == 0 {
		// All this item's trackers had already left the cycle because of the rate limit: it
		// was never queried, so it stays as it was (without advancing last_checked_at or
		// recording an error) to be first in the next cycle.
		return
	}
	if len(ok) == 0 {
		if it.Status == StatusWaiting {
			w.mark(ctx, it, failed(CheckTrackersUnreachable, "no tracker answered", redact(lastErr)), unanswered)
		} else {
			w.touch(ctx, it)
		}
		return
	}

	// Order: download BEFORE announcing news, so the downloaded release (or the one the
	// Cluster already had) is already in RecordSeen(notified=true) and does not generate a
	// double notice.
	if it.Status == StatusWaiting {
		if !w.grab(ctx, &it, all, c, unanswered) {
			return
		}
		w.announce(ctx, it, ok, c)
		return
	}
	w.announce(ctx, it, ok, c)
	// An item that did not go through the download branch (WATCHING or monitored GRABBED):
	// only advance last_checked_at without overwriting last_result/last_detail.
	w.touch(ctx, it)
}

// filterWork drops what is not the item's movie: another work (TMDB id, year, series mark in
// the name — SameWork) and, when the site profile says which categories are movies, what is
// outside them. A profile that does not say (known=false without error) does not filter; an
// error in MovieCategoryIDs is a failure of that tracker for the item (it does not turn off
// the cycle's filter).
func (w *Worker) filterWork(ctx context.Context, it Item, tr TrackerRef, rels []Release, c *cycle) ([]Release, error) {
	year := 0
	if it.Year != nil {
		year = *it.Year
	}
	mc, cached := c.movieCat[tr.ID]
	if !cached {
		ids, known, err := w.cat.MovieCategoryIDs(ctx, tr)
		if err != nil {
			w.logger.Warn("reading the movie categories of the tracker profile", "tracker", tr.Name, "error", redact(err))
			return nil, err
		}
		mc = movieCategories{ids: ids, known: known}
		c.movieCat[tr.ID] = mc
	}
	out := make([]Release, 0, len(rels))
	for _, r := range rels {
		if !SameWork(it.TMDBID, year, r) {
			continue
		}
		if mc.known && !slices.Contains(mc.ids, r.CategoryID) {
			continue
		}
		// The pair (tracker, id) is the key of the seen history: the release has to carry the
		// tracker that returned it, otherwise the same id on two sites becomes one.
		r.TrackerID = tr.ID
		out = append(out, r)
	}
	return out, nil
}

// announce records the new releases of the trackers queried SUCCESSFULLY and announces them.
// The baseline is PER TRACKER and only holds when the listing came COMPLETE: on a partial
// listing it records what came without announcing and leaves it to be settled in the next
// cycle. A waiting movie is followed until it downloads, even with the other releases notice
// off; after downloading, only the monitored one, and only for releases that match (ADR-050).
func (w *Worker) announce(ctx context.Context, it Item, ok []query, c *cycle) {
	if !it.WatchReleases && it.Status != StatusWaiting {
		return
	}
	seen, err := w.svc.Seen(ctx, it.ID)
	if err != nil {
		w.logger.Error("reading seen releases of the wishlist item", "item", it.ID, "error", err)
		return
	}
	baselines, err := w.svc.Baselined(ctx, it.ID)
	if err != nil {
		w.logger.Error("reading baselines of the wishlist item", "item", it.ID, "error", err)
		return
	}
	var fresh []Release
	var refused []Rejection
	for _, q := range ok {
		if !baselines[q.tr.ID] {
			if err := w.svc.RecordSeen(ctx, it.ID, q.rels, false); err != nil {
				w.logger.Error("recording the baseline of the wishlist item", "item", it.ID, "error", err)
				continue
			}
			if q.complete {
				if err := w.svc.SetBaseline(ctx, it.ID, q.tr.ID); err != nil {
					w.logger.Error("recording the baseline of the wishlist item", "item", it.ID, "error", err)
				}
			}
			continue
		}
		matching, rest := NewReleases(it.Criteria, q.rels, seen)
		fresh = append(fresh, matching...)
		refused = append(refused, rest...)
	}
	w.announceNew(ctx, it, fresh, c)
	if it.Status != StatusGrabbed {
		// With a matching release in the same pass, the launch has already been announced.
		w.announceRefused(ctx, it, refused, len(fresh) == 0, c)
	}
}

// announceRefused tells that the movie came out outside the criteria: ONE notice per pass,
// with all the new refused ones. As in announceNew, it writes before announcing so it does not
// repeat. With tell=false it only records.
func (w *Worker) announceRefused(ctx context.Context, it Item, refused []Rejection, tell bool, c *cycle) {
	if len(refused) == 0 {
		return
	}
	rels := make([]Release, len(refused))
	for i := range refused {
		refused[i].Release = withoutLink(refused[i].Release)
		rels[i] = refused[i].Release
	}
	if err := w.svc.RecordSeen(ctx, it.ID, rels, tell); err != nil {
		w.logger.Error("recording refused releases of the wishlist item", "item", it.ID, "error", err)
		return
	}
	if !tell {
		return
	}
	w.ann.Refused(ctx, it, refused, c.names(rels))
}

// announceNew records ALL the new releases before announcing (database failure → nothing goes
// out: losing a notice is better than repeating it every cycle). Up to maxNewsPerItem: one
// NewRelease per release; above the cap: no individual ones and one NewReleasesSummary with
// the count.
func (w *Worker) announceNew(ctx context.Context, it Item, fresh []Release, c *cycle) {
	if len(fresh) == 0 {
		return
	}
	if err := w.svc.RecordSeen(ctx, it.ID, fresh, true); err != nil {
		w.logger.Error("recording seen releases of the wishlist item", "item", it.ID, "error", err)
		return
	}
	if len(fresh) > maxNewsPerItem {
		w.ann.NewReleasesSummary(ctx, it, len(fresh), c.names(fresh))
		return
	}
	for _, r := range fresh {
		w.ann.NewRelease(ctx, it, withoutLink(r), c.tracker(r.TrackerID).Name)
	}
}

// grab chooses the SMALLEST release that matches and puts it in the Cluster through the normal
// path. It separates a release failure (tracker refused the .torrent, timeout, invalid
// .torrent → try the next best, up to maxGrabAttempts) from a Cluster failure (no Node, no
// space, database down → stop for this cycle). It returns false when the item is no longer
// WAITING or the record failed, signalling that announce must not run next. Once downloaded,
// the in-memory item becomes GRABBED: the notices that follow no longer treat it as waiting.
func (w *Worker) grab(ctx context.Context, it *Item, all []Release, c *cycle, unanswered []string) bool {
	// An edit during the .torrent fetch changes updated_at: the reread before the Adder
	// compares with this stamp to evaluate the chosen release again with the new criteria.
	initial := it.UpdatedAt
	candidates := make([]Release, 0, len(all))
	var skipped *Check
	for _, r := range all {
		if check, refused := w.refusedOtherVersion(*it, r); refused {
			if matches, _ := Evaluate(it.Criteria, r); matches {
				if skipped == nil {
					skipped = &check
				}
				continue
			}
		}
		candidates = append(candidates, r)
	}
	if chosen, rejected := Pick(it.Criteria, candidates); chosen == nil {
		switch {
		case skipped != nil:
			w.mark(ctx, *it, *skipped, unanswered)
		case len(all) == 0:
			w.mark(ctx, *it, Check{Result: ResultNoRelease, Reason: CheckNoRelease, Detail: Summary(0, nil)}, unanswered)
		default:
			w.mark(ctx, *it, Check{
				Result: ResultNoMatch, Reason: CheckNoMatch,
				Params: map[string]any{"total": len(all), "counts": rejectionCounts(rejected)},
				Detail: Summary(len(all), rejected),
			}, unanswered)
		}
		return true
	}

	var lastErr error
	for attempts := 0; attempts < maxGrabAttempts; {
		best, _ := Pick(it.Criteria, candidates)
		if best == nil {
			break
		}
		tr := c.tracker(best.TrackerID)
		data, err := w.cat.FetchTorrent(ctx, tr, *best)
		if err != nil {
			lastErr = err
			if errors.Is(err, unit3d.ErrRateLimited) {
				// A rate limit is a tracker failure, not a release failure: it does not spend
				// a maxGrabAttempts attempt; withoutTracker guarantees the loop ends.
				c.limited[tr.ID] = true
				w.logger.Warn("tracker rate limited the .torrent download; out for the rest of the cycle", "tracker", tr.Name, "item", it.ID)
				candidates = withoutTracker(candidates, tr.ID)
				if !slices.Contains(unanswered, tr.Name) {
					unanswered = append(unanswered, tr.Name)
				}
				continue
			}
			w.logger.Warn("downloading wishlist release", "tracker", tr.Name, "item", it.ID, "release", best.ID, "error", redact(err))
			candidates = withoutRelease(candidates, *best)
			attempts++
			continue
		}
		if _, parseErr := torrentfile.Parse(data); parseErr != nil {
			lastErr = fmt.Errorf("invalid .torrent file: %w", parseErr)
			w.logger.Warn("invalid wishlist .torrent file", "tracker", tr.Name, "item", it.ID, "release", best.ID, "error", redact(parseErr))
			candidates = withoutRelease(candidates, *best)
			attempts++
			continue
		}

		// Revalidate right BEFORE adding: the operator may have cancelled or removed it, or
		// another check may have downloaded while we fetched the .torrent.
		current, err := w.svc.Get(ctx, it.ID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				w.forgetOtherVersion(it.ID)
			} else {
				w.logger.Error("rereading wishlist item before adding", "item", it.ID, "error", err)
				const what = "failed to reread the item before adding" // the database error stays in the log
				w.mark(ctx, *it, Check{Result: ResultError, Reason: CheckAddFailed,
					Params: map[string]any{"detail": what}, Detail: what}, unanswered)
			}
			return false
		}
		if current.Status != StatusWaiting {
			w.forgetOtherVersion(it.ID)
			w.logger.Info("wishlist item stopped waiting for a download before adding", "item", it.ID, "status", current.Status)
			return false
		}
		// Criteria edited while the .torrent was being fetched: the chosen release may not
		// meet the new request. Stop without adding and without recording a stale outcome —
		// the next check evaluates again with the new criteria.
		if !current.UpdatedAt.Equal(initial) {
			if matches, _ := Evaluate(current.Criteria, *best); !matches {
				w.logger.Info("wishlist item edited before adding; release does not meet the new criteria", "item", it.ID)
				return false
			}
		}
		*it = current

		res, addErr := w.add.AddFile(ctx, data)
		if addErr != nil {
			// Unexpected failure of the adapter itself: it is a Cluster problem, not a release
			// problem.
			w.logger.Warn("adding wishlist torrent", "tracker", tr.Name, "item", it.ID, "release", best.ID, "error", redact(addErr))
			w.mark(ctx, *it, failed(CheckAddFailed, "failed to add the torrent", redact(addErr)), unanswered)
			return true
		}
		switch res.Outcome {
		case AddOK, AddAlreadyHave:
			g := Grab{
				TorrentID:   res.TorrentID,
				TrackerID:   tr.ID,
				ReleaseID:   best.ID,
				ReleaseName: best.Name,
				SizeBytes:   best.SizeBytes,
				Reason:      CheckGrabbed,
				Params:      map[string]any{"tracker": tr.Name, "release": best.Name},
				Detail:      fmt.Sprintf("downloaded from %s: %s", tr.Name, best.Name),
			}
			if res.Outcome == AddAlreadyHave {
				g.Reason = CheckAlreadyInCluster
				g.Params = map[string]any{"release": best.Name}
				g.Detail = fmt.Sprintf("the Cluster already had this release (%s)", best.Name)
			}
			if len(unanswered) > 0 {
				g.Params["unanswered"] = unanswered
			}
			return w.recordGrab(ctx, it, *best, tr, g, res.Outcome == AddOK)
		case AddOtherVersion:
			detail := res.Detail
			if detail == "" {
				detail = "the Cluster already has another version of this movie"
			}
			versions := res.Versions
			if versions == nil {
				versions = []string{} // the contract says a list, possibly empty
			}
			check := Check{Result: ResultNoMatch, Reason: CheckOtherVersion,
				Params: map[string]any{"versions": versions}, Detail: redactText(detail)}
			w.rememberOtherVersion(*it, *best, check)
			w.mark(ctx, *it, check, unanswered)
			return true
		case AddClusterFailed:
			detail := res.Detail
			if detail == "" {
				detail = "failed to add the torrent to the Cluster"
			}
			detail = redactText(detail)
			switch res.Reason {
			case CheckNoEligibleNode:
				nodes := res.Nodes
				if nodes == nil {
					nodes = []string{}
				}
				w.mark(ctx, *it, Check{Result: ResultError, Reason: res.Reason,
					Params: map[string]any{"nodes": nodes}, Detail: detail}, unanswered)
			case CheckNoNodeWithSpace:
				w.mark(ctx, *it, Check{Result: ResultError, Reason: res.Reason, Detail: detail}, unanswered)
			default:
				w.mark(ctx, *it, failed(CheckAddFailed, "failed to add the torrent", detail), unanswered)
			}
			return true
		default:
			w.mark(ctx, *it, failed(CheckAddFailed, "failed to add the torrent",
				fmt.Sprintf("unknown outcome while adding the torrent (%d)", res.Outcome)), unanswered)
			return true
		}
	}
	w.mark(ctx, *it, failed(CheckDownloadFailed, "failed to download the .torrent", redact(lastErr)), unanswered)
	return true
}

// recordGrab writes the download on the item and announces it. When the torrent has just
// entered the Cluster (addedNow), the writes (MarkGrabbed, RecordSeen) and the announcement
// use their own context with a short deadline, detached from the caller's cancellation — the
// CheckItem deadline must not lose the record of a torrent already added. If MarkGrabbed still
// returns an error or false (the operator cancelled, or another check downloaded between the
// reread and the write), it does NOT delete the torrent and announces Orphaned for the
// operator to decide. If MarkGrabbed works and RecordSeen fails, it logs the error and still
// announces Grabbed and returns true: the download happened and the operator has to know.
func (w *Worker) recordGrab(ctx context.Context, item *Item, r Release, tr TrackerRef, g Grab, addedNow bool) bool {
	it := *item
	writeCtx := ctx
	if addedNow {
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), grabPersistTimeout)
		defer cancel()
	}
	ok, err := w.svc.MarkGrabbed(writeCtx, it.ID, g)
	if err != nil {
		w.logger.Error("recording the download of the wishlist item", "item", it.ID, "error", err)
		if addedNow {
			w.ann.Orphaned(writeCtx, it, withoutLink(r), tr.Name, g.TorrentID)
		}
		return false
	}
	w.forgetOtherVersion(it.ID)
	if !ok {
		w.logger.Info("wishlist item stopped waiting for a download after the addition", "item", it.ID)
		if addedNow {
			w.ann.Orphaned(writeCtx, it, withoutLink(r), tr.Name, g.TorrentID)
		}
		return false
	}
	item.Status = StatusGrabbed
	if it.WatchReleases {
		if err := w.svc.RecordSeen(writeCtx, it.ID, []Release{r}, true); err != nil {
			w.logger.Error("recording seen releases of the wishlist item", "item", it.ID, "error", err)
		}
	}
	if addedNow {
		w.ann.Grabbed(writeCtx, it, withoutLink(r), tr.Name, g.TorrentID)
	}
	return true
}

// editedMeanwhile tells whether the item was edited since the read that based this check:
// writing a stale outcome over new criteria would show the operator a reason that no longer
// holds. If the reread fails, it returns false and the write goes on — silently losing the
// outcome (errors included) would be worse.
func (w *Worker) editedMeanwhile(ctx context.Context, it Item) bool {
	current, err := w.svc.Get(ctx, it.ID)
	if err != nil {
		return false
	}
	if !current.UpdatedAt.Equal(it.UpdatedAt) {
		w.logger.Debug("wishlist item edited during the check; stale outcome discarded", "item", it.ID)
		return true
	}
	return false
}

// mark records the check's outcome. When only SOME trackers failed, the reason says which: "3
// releases, none dubbed" without it would hide that the tracker holding the dubbed one did not
// answer.
func (w *Worker) mark(ctx context.Context, it Item, c Check, unanswered []string) {
	if w.editedMeanwhile(ctx, it) {
		return
	}
	if len(unanswered) > 0 {
		// A copy: the Check may be the one remembered for the other version refusal.
		params := map[string]any{"unanswered": unanswered}
		maps.Copy(params, c.Params)
		c.Params = params
		c.Detail += " (no answer from: " + strings.Join(unanswered, ", ") + ")"
	}
	if err := w.svc.MarkChecked(ctx, it.ID, c); err != nil {
		w.logger.Error("recording the check of the wishlist item", "item", it.ID, "error", err)
	}
}

// touch advances last_checked_at without touching last_result/last_detail.
func (w *Worker) touch(ctx context.Context, it Item) {
	if w.editedMeanwhile(ctx, it) {
		return
	}
	if err := w.svc.Touch(ctx, it.ID); err != nil {
		w.logger.Error("advancing the check of the wishlist item", "item", it.ID, "error", err)
	}
}

// withoutRelease removes the failed release from the candidate list, so Pick chooses the next
// best.
func withoutRelease(rels []Release, r Release) []Release {
	out := make([]Release, 0, len(rels))
	for _, x := range rels {
		if x.TrackerID == r.TrackerID && x.ID == r.ID {
			continue
		}
		out = append(out, x)
	}
	return out
}

// withoutTracker drops every release of a tracker that rate limited, so it is not insisted on
// for the same item or in the rest of the cycle.
func withoutTracker(rels []Release, trackerID string) []Release {
	out := make([]Release, 0, len(rels))
	for _, x := range rels {
		if x.TrackerID == trackerID {
			continue
		}
		out = append(out, x)
	}
	return out
}

// withoutLink clears the DownloadLink (which carries the operator's passkey) before handing
// the release to the Announcer or any layer outside the .torrent fetch.
func withoutLink(r Release) Release {
	r.DownloadLink = ""
	return r
}

var (
	// reCredential matches the query pair that carries a secret; reURL, any whole URL.
	reCredential = regexp.MustCompile(`(?i)(api_token|passkey|api_key|token|key)=[^\s&"']+`)
	// The UNIT3D passkey goes in the download PATH (/torrents/download/<id>.<passkey>), not in
	// the query: without these two cuts it would escape whole when the message carries only
	// the path (DeniedError, response body) instead of the full URL. rePasskeyShort is the
	// generic form of other sites, with a floor of 16 characters so a short suffix that is no
	// secret is not redacted (e.g. "/download/42.key").
	rePasskeyUNIT3D = regexp.MustCompile(`(/torrents/download/\d+\.)[A-Za-z0-9]+`)
	rePasskeyShort  = regexp.MustCompile(`(/download/\d+\.)[A-Za-z0-9]{16,}`)
	reURL           = regexp.MustCompile(`https?://[^\s"']+`)
)

// redactText removes credentials and URLs from a message before it goes to last_detail or the
// log.
func redactText(msg string) string {
	msg = reCredential.ReplaceAllString(msg, "$1=…")
	msg = rePasskeyUNIT3D.ReplaceAllString(msg, "$1…")
	msg = rePasskeyShort.ReplaceAllString(msg, "$1…")
	return reURL.ReplaceAllString(msg, "…")
}

// redact cleans the error before it goes to last_detail, log or notification. unit3d already
// cuts the URL from its own errors, but Catalog is an interface: an adapter may bring the raw
// error of another layer, and the download_link path carries the operator's passkey.
func redact(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return redactText(err.Error())
}
