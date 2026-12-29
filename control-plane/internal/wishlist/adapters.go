// Real adapters of the Wishlist Worker's dependencies (ADR-049):
// - CatalogAdapter: tracker.Service + trackerprofile.Service + unit3d
// - AdderAdapter: torrent.Service (with default options and translation of domain errors)
// - AnnouncerAdapter: activity.Recorder (Feed + external telemetry via notify.ActivityHook)
// Each adapter depends only on small interfaces satisfied structurally by the real services —
// so all are testable without a database and without the wishlist package importing api.
package wishlist

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/rbferreira/seedgrid/control-plane/internal/activity"
	"github.com/rbferreira/seedgrid/control-plane/internal/scheduler"
	"github.com/rbferreira/seedgrid/control-plane/internal/torrent"
	"github.com/rbferreira/seedgrid/control-plane/internal/torrentfile"
	"github.com/rbferreira/seedgrid/control-plane/internal/tracker"
	"github.com/rbferreira/seedgrid/control-plane/internal/trackerprofile"
	"github.com/rbferreira/seedgrid/control-plane/internal/unit3d"
)

// fetchTorrentBudget is the longest a .torrent download from a tracker may take — same budget
// used in manual seeding (ADR-040 §4).
const fetchTorrentBudget = 25 * time.Second

// TrackerProvider gives the Cluster's live trackers and the API access credentials. Satisfied
// structurally by *tracker.Service.
type TrackerProvider interface {
	List(ctx context.Context) ([]tracker.Tracker, error)
	ForPublish(ctx context.Context, id string) (tracker.Secret, error)
}

// ProfileProvider reads a tracker's site profile (taxonomy). Satisfied structurally by
// *trackerprofile.Service.
type ProfileProvider interface {
	Get(ctx context.Context, trackerID string) (trackerprofile.Profile, error)
}

// TorrentAdder is the subset of torrent.Service used to add a .torrent to the Cluster and
// resolve the existing id on a duplicate. Satisfied by *torrent.Service.
type TorrentAdder interface {
	AddFile(ctx context.Context, data []byte, opts torrent.AddOptions) (torrent.Torrent, error)
	IDByHash(ctx context.Context, hash string) (string, error)
}

// ActivityRecorder writes entries to the orchestration Feed (which in turn triggers external
// telemetry via notify.ActivityHook). Satisfied by *activity.Recorder.
type ActivityRecorder interface {
	Record(ctx context.Context, e activity.Entry) error
}

// Compile time guarantee that the adapters satisfy the Worker's interfaces and the concrete
// services satisfy the providers.
var (
	_ Catalog          = (*CatalogAdapter)(nil)
	_ Adder            = (*AdderAdapter)(nil)
	_ Announcer        = (*AnnouncerAdapter)(nil)
	_ TrackerProvider  = (*tracker.Service)(nil)
	_ ProfileProvider  = (*trackerprofile.Service)(nil)
	_ TorrentAdder     = (*torrent.Service)(nil)
	_ ActivityRecorder = (*activity.Recorder)(nil)
)

// CatalogAdapter implements Catalog over tracker.Service, trackerprofile.Service and unit3d.
type CatalogAdapter struct {
	trackers TrackerProvider
	profiles ProfileProvider
}

// NewCatalogAdapter creates the wishlist's real catalog adapter.
func NewCatalogAdapter(trackers TrackerProvider, profiles ProfileProvider) *CatalogAdapter {
	return &CatalogAdapter{trackers: trackers, profiles: profiles}
}

// Trackers returns only the live trackers that have api_url and api_token configured.
func (c *CatalogAdapter) Trackers(ctx context.Context) ([]TrackerRef, error) {
	ts, err := c.trackers.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing trackers: %w", err)
	}
	out := make([]TrackerRef, 0, len(ts))
	for _, t := range ts {
		if strings.TrimSpace(t.APIURL) == "" || !t.HasAPIToken {
			continue
		}
		out = append(out, TrackerRef{ID: t.ID, Name: t.Name})
	}
	return out, nil
}

// credentials reads a tracker's API URL and token, refusing a half configured one.
func (c *CatalogAdapter) credentials(ctx context.Context, tr TrackerRef) (tracker.Secret, error) {
	sec, err := c.trackers.ForPublish(ctx, tr.ID)
	if err != nil {
		return tracker.Secret{}, fmt.Errorf("credentials of tracker %s: %w", tr.Name, err)
	}
	if strings.TrimSpace(sec.APIURL) == "" || strings.TrimSpace(sec.APIToken) == "" {
		return tracker.Secret{}, fmt.Errorf("tracker %s has no API configured", tr.Name)
	}
	return sec, nil
}

// Latest returns the first page of the unfiltered catalog, which UNIT3D sorts from newest to
// oldest.
func (c *CatalogAdapter) Latest(ctx context.Context, tr TrackerRef) ([]Release, error) {
	sec, err := c.credentials(ctx, tr)
	if err != nil {
		return nil, err
	}
	res, err := unit3d.Browse(ctx, sec.APIURL, sec.APIToken, "", "")
	if err != nil {
		return nil, sanitizeTrackerError(err, sec.APIToken)
	}
	out := make([]Release, 0, len(res.Items))
	for _, it := range res.Items {
		out = append(out, FromBrowseItem(tr.ID, it, res.Links[it.ID]))
	}
	return out, nil
}

// Releases pages unit3d.BrowseByTMDB up to maxPages or until the cursor ends, pausing between
// pages. complete is false when it stopped at the cap with more pages to come, when the site
// ignored the TMDB filter (BrowseResult.FilterIgnored) or when the cursor stopped moving.
func (c *CatalogAdapter) Releases(ctx context.Context, tr TrackerRef, tmdbID, maxPages int, pause time.Duration) ([]Release, bool, error) {
	sec, err := c.credentials(ctx, tr)
	if err != nil {
		return nil, false, err
	}
	if maxPages < 1 {
		maxPages = 1
	}

	var out []Release
	cursor := ""
	// The loop only ends through the returns below (cursor exhausted, filter ignored, cursor
	// not moving or page cap): there is no exit through the loop condition.
	for page := 0; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		res, err := unit3d.BrowseByTMDB(ctx, sec.APIURL, sec.APIToken, tmdbID, cursor)
		if err != nil {
			return nil, false, sanitizeTrackerError(err, sec.APIToken)
		}
		for _, it := range res.Items {
			out = append(out, FromBrowseItem(tr.ID, it, res.Links[it.ID]))
		}
		if res.FilterIgnored {
			return out, false, nil
		}
		if res.NextCursor == "" {
			return out, true, nil
		}
		// A cursor that does not move: the site returned the same page again. Insisting would
		// only spend the rate limit rereading what already came — what we collected is valid,
		// but the search is incomplete.
		if res.NextCursor == cursor {
			return out, false, nil
		}
		if page == maxPages-1 {
			return out, false, nil
		}
		cursor = res.NextCursor
		if err := waitPause(ctx, pause); err != nil {
			return nil, false, err
		}
	}
}

// MovieCategoryIDs reads the ids of the category axis marked with kind == movie in the
// tracker's profile. known == false (without error) when the tracker has no profile or the
// profile marks no category as movie.
func (c *CatalogAdapter) MovieCategoryIDs(ctx context.Context, tr TrackerRef) ([]int, bool, error) {
	if c.profiles == nil {
		return nil, false, nil
	}
	p, err := c.profiles.Get(ctx, tr.ID)
	if err != nil {
		return nil, false, fmt.Errorf("reading the profile of tracker %s: %w", tr.Name, err)
	}
	var ids []int
	for _, term := range p.Taxonomy[trackerprofile.AxisCategory] {
		if term.Kind == trackerprofile.KindMovie {
			ids = append(ids, term.ID)
		}
	}
	if len(ids) == 0 {
		return nil, false, nil
	}
	return ids, true, nil
}

// FetchTorrent downloads the .torrent bytes using r.DownloadLink when filled or, without it,
// querying /api/torrents/{id} — same flow as manual seeding, with its own time budget and
// without leaking credentials in network errors.
func (c *CatalogAdapter) FetchTorrent(ctx context.Context, tr TrackerRef, r Release) ([]byte, error) {
	sec, err := c.trackers.ForPublish(ctx, tr.ID)
	if err != nil {
		return nil, fmt.Errorf("credentials of tracker %s: %w", tr.Name, err)
	}
	link := strings.TrimSpace(r.DownloadLink)
	if strings.TrimSpace(sec.APIToken) == "" || (link == "" && strings.TrimSpace(sec.APIURL) == "") {
		return nil, fmt.Errorf("tracker %s has no API configured", tr.Name)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, fetchTorrentBudget)
	defer cancel()

	var data []byte
	if link != "" {
		data, err = unit3d.DownloadFromLink(fetchCtx, link, sec.APIToken)
	} else {
		data, err = unit3d.FetchTorrent(fetchCtx, sec.APIURL, sec.APIToken, r.ID)
	}
	if err != nil {
		return nil, sanitizeTrackerError(err, sec.APIToken, link)
	}
	return data, nil
}

// waitPause waits d between catalog pages and between cycle items, without blocking context
// cancellation: it returns ctx.Err() if the context ends during the wait.
func waitPause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// sanitizeTrackerError guarantees that no secret (api_token, download_link/passkey or URL)
// escapes in an error returned by the adapter. Already clean text returns the error untouched;
// rewritten text comes back by TYPE, because the layer above picks the remedy with
// errors.Is/As (429 asks for waiting, a denial asks for a look at the account, cancellation is
// not a tracker failure) — an errors.New here would turn all of them into a generic download
// failure.
func sanitizeTrackerError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := cutSecrets(redact(err), secrets)
	if msg == err.Error() {
		return err
	}
	var denied *unit3d.DeniedError
	switch {
	case errors.As(err, &denied):
		return &unit3d.DeniedError{
			FinalPath: cutSecrets(redactText(denied.FinalPath), secrets),
			Status:    denied.Status,
		}
	case errors.Is(err, unit3d.ErrRateLimited):
		return rewrapSentinel(msg, unit3d.ErrRateLimited)
	case errors.Is(err, unit3d.ErrTimeout):
		return rewrapSentinel(msg, unit3d.ErrTimeout)
	case errors.Is(err, context.DeadlineExceeded):
		return rewrapSentinel(msg, context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return rewrapSentinel(msg, context.Canceled)
	default:
		return errors.New(msg)
	}
}

// cutSecrets replaces each known secret of the call (api_token, download_link) with "…", on
// top of the generic credential cut already done on the text.
func cutSecrets(msg string, secrets []string) string {
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "…")
		}
	}
	return msg
}

// rewrapSentinel returns the clean text still recognizable by errors.Is. The sentinel's
// sentence is usually already in the message (unit3d writes it with %w): in that case it takes
// the place of the sentence itself instead of being prefixed — prefixing would repeat the same
// text twice in last_detail and in the log.
func rewrapSentinel(msg string, sentinel error) error {
	txt := sentinel.Error()
	i := strings.Index(msg, txt)
	if i < 0 {
		return fmt.Errorf("%w: %s", sentinel, msg)
	}
	return fmt.Errorf("%s%w%s", msg[:i], sentinel, msg[i+len(txt):])
}

// AdderAdapter implements Adder over torrent.Service, with default options (neither duplicates
// nor other versions allowed) and translating each domain error into an AddResult.
type AdderAdapter struct {
	torrents TorrentAdder
}

// NewAdderAdapter creates the wishlist's torrent adding adapter.
func NewAdderAdapter(torrents TorrentAdder) *AdderAdapter {
	return &AdderAdapter{torrents: torrents}
}

// AddFile sends the .torrent down the Cluster's normal path (Scheduler, guards, admission) and
// translates the expected outcomes into AddResult. An unexpected failure goes up as an error.
func (a *AdderAdapter) AddFile(ctx context.Context, data []byte) (AddResult, error) {
	t, err := a.torrents.AddFile(ctx, data, torrent.AddOptions{})
	if err == nil {
		return AddResult{Outcome: AddOK, TorrentID: t.ID}, nil
	}
	var dup *torrent.DuplicateError
	if errors.As(err, &dup) {
		var existingID string
		if meta, perr := torrentfile.Parse(data); perr == nil && meta.InfoHash != "" {
			if id, ierr := a.torrents.IDByHash(ctx, meta.InfoHash); ierr == nil {
				existingID = id
			}
		}
		return AddResult{Outcome: AddAlreadyHave, TorrentID: existingID}, nil
	}
	var other *torrent.OtherVersionsError
	if errors.As(err, &other) {
		res := AddResult{Outcome: AddOtherVersion}
		for _, v := range other.Versions {
			res.Versions = append(res.Versions, v.Name)
		}
		if len(res.Versions) > 0 {
			res.Detail = other.Error()
		}
		return res, nil
	}
	// The scheduler's errors are typed and already say why, in English: reused as the fallback.
	if errors.Is(err, scheduler.ErrNoEligibleNode) {
		res := AddResult{Outcome: AddClusterFailed, Reason: CheckNoEligibleNode, Detail: err.Error()}
		var noNode *scheduler.NoEligibleNodeError
		if errors.As(err, &noNode) {
			res.Nodes = noNode.BlockedByStorage
		}
		return res, nil
	}
	if errors.Is(err, scheduler.ErrNoNodeWithSpace) {
		return AddResult{Outcome: AddClusterFailed, Reason: CheckNoNodeWithSpace, Detail: err.Error()}, nil
	}
	return AddResult{}, err
}

// AnnouncerAdapter implements Announcer writing to the Feed (activity.Recorder). External
// telemetry (Telegram, Discord, webhook) leaves through the hook already connected to the
// Recorder in main.
type AnnouncerAdapter struct {
	rec    ActivityRecorder
	logger *slog.Logger
}

// NewAnnouncerAdapter creates the wishlist's announcement adapter.
func NewAnnouncerAdapter(rec ActivityRecorder, logger *slog.Logger) *AnnouncerAdapter {
	return &AnnouncerAdapter{rec: rec, logger: logger}
}

func (a *AnnouncerAdapter) record(ctx context.Context, e activity.Entry) {
	if a.rec == nil {
		return
	}
	if err := a.rec.Record(ctx, e); err != nil && a.logger != nil {
		a.logger.Warn("recording wishlist activity in the Feed", "kind", e.Kind, "error", err)
	}
}

// movieTitleYear formats "Title (year)" when there is a year; otherwise just the title.
func movieTitleYear(it Item) string {
	if it.Year != nil && *it.Year > 0 {
		return fmt.Sprintf("%s (%d)", it.Title, *it.Year)
	}
	return it.Title
}

func (a *AnnouncerAdapter) Grabbed(ctx context.Context, it Item, r Release, trackerName, torrentID string) {
	movie := movieTitleYear(it)
	msg := fmt.Sprintf("Wishlist: «%s» found — queued for download", movie)
	if trackerName != "" {
		msg = fmt.Sprintf("Wishlist: «%s» found on %s — queued for download", movie, trackerName)
	}
	a.record(ctx, activity.Entry{
		Kind:        activity.KindWishlistGrabbed,
		TorrentID:   torrentID,
		TorrentName: r.Name,
		Message:     msg,
		Detail: map[string]any{
			"item_id":    it.ID,
			"tmdb_id":    it.TMDBID,
			"movie":      movie,
			"release_id": r.ID,
			"release":    r.Name,
			"size_bytes": r.SizeBytes,
			"tracker":    trackerName,
		},
	})
}

func (a *AnnouncerAdapter) NewRelease(ctx context.Context, it Item, r Release, trackerName string) {
	movie := movieTitleYear(it)
	msg := fmt.Sprintf("New release of «%s»: %s", movie, r.Name)
	if trackerName != "" {
		msg = fmt.Sprintf("New release of «%s» on %s: %s", movie, trackerName, r.Name)
	}
	a.record(ctx, activity.Entry{
		Kind:        activity.KindWishlistNewRelease,
		TorrentName: r.Name,
		Message:     msg,
		Detail: map[string]any{
			"item_id":    it.ID,
			"tmdb_id":    it.TMDBID,
			"movie":      movie,
			"release_id": r.ID,
			"release":    r.Name,
			"size_bytes": r.SizeBytes,
			"tracker":    trackerName,
		},
	})
}

func (a *AnnouncerAdapter) NewReleasesSummary(ctx context.Context, it Item, count int, trackerNames []string) {
	movie := movieTitleYear(it)
	msg := fmt.Sprintf("%d new releases of «%s»", count, it.Title)
	if len(trackerNames) > 0 {
		msg += " (" + strings.Join(trackerNames, ", ") + ")"
	}
	a.record(ctx, activity.Entry{
		Kind:    activity.KindWishlistNewReleases,
		Message: msg,
		Detail: map[string]any{
			"item_id":  it.ID,
			"tmdb_id":  it.TMDBID,
			"movie":    movie,
			"title":    it.Title,
			"count":    count,
			"trackers": trackerNames,
		},
	})
}

// Refused announces the release that was not downloaded: the one that came closest to
// matching, with the reason, and how many others fell outside the criteria in the same pass.
func (a *AnnouncerAdapter) Refused(ctx context.Context, it Item, refused []Rejection, trackerNames []string) {
	movie := movieTitleYear(it)
	rej := closest(refused)
	others := len(refused) - 1
	where := ""
	if len(trackerNames) > 0 {
		where = " on " + strings.Join(trackerNames, ", ")
	}
	msg := fmt.Sprintf("Wishlist: «%s» is out%s, but was not downloaded: %s", movie, where, rej.Detail)
	if others > 0 {
		msg += fmt.Sprintf(" (and %d more outside the criteria)", others)
	}
	detail := map[string]any{
		"item_id":     it.ID,
		"tmdb_id":     it.TMDBID,
		"movie":       movie,
		"release_id":  rej.Release.ID,
		"release":     rej.Release.Name,
		"size_bytes":  rej.Release.SizeBytes,
		"trackers":    trackerNames,
		"reason":      rej.Detail,
		"reason_code": rej.Code,
		"others":      others,
	}
	// The params of the code, flattened next to it (the size ones repeat the release's size).
	maps.Copy(detail, rej.Params)
	a.record(ctx, activity.Entry{
		Kind:        activity.KindWishlistRefused,
		TorrentName: rej.Release.Name,
		Message:     msg,
		Detail:      detail,
	})
}

func (a *AnnouncerAdapter) Orphaned(ctx context.Context, it Item, r Release, trackerName, torrentID string) {
	movie := movieTitleYear(it)
	msg := fmt.Sprintf("Wishlist: torrent added for «%s», but the item stopped waiting for a download at that very moment", movie)
	a.record(ctx, activity.Entry{
		Kind:        activity.KindWishlistOrphaned,
		TorrentID:   torrentID,
		TorrentName: r.Name,
		Message:     msg,
		Detail: map[string]any{
			"item_id":    it.ID,
			"tmdb_id":    it.TMDBID,
			"movie":      movie,
			"release_id": r.ID,
			"release":    r.Name,
			"size_bytes": r.SizeBytes,
			"tracker":    trackerName,
		},
	})
}
