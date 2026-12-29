package wishlist

import (
	"encoding/json"
	"time"
)

// Item status (`status` column of wishlist_items). WAITING waits for a release that matches in
// order to download it; GRABBED downloaded; WATCHING is only monitored (already in the Cluster
// by another path, nothing to download); CANCELLED gave up.
const (
	StatusWaiting   = "WAITING"
	StatusGrabbed   = "GRABBED"
	StatusWatching  = "WATCHING"
	StatusCancelled = "CANCELLED"
)

// `last_result` codes: the short outcome of the Worker's last check.
const (
	ResultNoRelease = "no_release" // the trackers' catalog is empty for the movie
	ResultNoMatch   = "no_match"   // there are releases, none matches the criteria
	ResultGrabbed   = "grabbed"    // a release matched and the torrent was queued
	ResultError     = "error"      // the check failed (tracker down, rate limit…)
)

// `last_reason` codes: what happened in the last check, as data (ADR-041). The reader builds the
// sentence from the code and `last_params`; `last_detail` is only the English fallback.
const (
	CheckNoRelease           = "no_release"
	CheckNoMatch             = "no_match"      // total, counts per rejection group
	CheckOtherVersion        = "other_version" // versions
	CheckGrabbed             = "grabbed"       // tracker, release
	CheckAlreadyInCluster    = "already_in_cluster"
	CheckNoTracker           = "no_tracker"
	CheckTrackersInactive    = "trackers_inactive"
	CheckTrackersUnreachable = "trackers_unreachable" // detail
	CheckNoEligibleNode      = "no_eligible_node"     // nodes
	CheckNoNodeWithSpace     = "no_node_with_space"
	CheckDownloadFailed      = "download_failed" // detail
	CheckAddFailed           = "add_failed"      // detail
)

// Check is the outcome of one verification, as recorded on the item. Every string in it has
// already been redacted: no tracker secret gets here.
type Check struct {
	Result string // one of the Result*
	Reason string // one of the Check*
	Params map[string]any
	Detail string // English fallback
}

// Item mirrors a row of wishlist_items (ADR-049). Pointers in nullable fields; the zero of
// Criteria means "no restriction". watch_releases is independent from the status: a GRABBED
// item can still be monitored.
type Item struct {
	ID                 string          `json:"id"`
	MediaType          string          `json:"media_type"`
	TMDBID             int             `json:"tmdb_id"`
	Title              string          `json:"title"`
	OriginalTitle      *string         `json:"original_title,omitempty"`
	Year               *int            `json:"year,omitempty"`
	PosterURL          *string         `json:"poster_url,omitempty"`
	ReleaseDate        *time.Time      `json:"release_date,omitempty"`
	Status             string          `json:"status"`
	WatchReleases      bool            `json:"watch_releases"`
	Criteria           Criteria        `json:"criteria"`
	TorrentID          *string         `json:"torrent_id,omitempty"`
	GrabbedTrackerID   *string         `json:"grabbed_tracker_id,omitempty"`
	GrabbedReleaseID   *string         `json:"grabbed_release_id,omitempty"`
	GrabbedReleaseName *string         `json:"grabbed_release_name,omitempty"`
	GrabbedSizeBytes   *int64          `json:"grabbed_size_bytes,omitempty"`
	GrabbedAt          *time.Time      `json:"grabbed_at,omitempty"`
	LastCheckedAt      *time.Time      `json:"last_checked_at,omitempty"`
	LastResult         *string         `json:"last_result,omitempty"`
	LastDetail         *string         `json:"last_detail,omitempty"`
	LastReason         *string         `json:"last_reason,omitempty"`
	LastParams         json.RawMessage `json:"last_params,omitempty"`
	CreatedBy          *string         `json:"created_by,omitempty"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
	DeletedAt          *time.Time      `json:"deleted_at,omitempty"`
}

// SeenRelease mirrors a row of wishlist_releases: a release already seen for the item. Null
// NotifiedAt = recorded as known without a notice (the baseline when monitoring is turned on);
// only releases that show up later generate a notice.
type SeenRelease struct {
	ItemID      string     `json:"item_id"`
	TrackerID   string     `json:"tracker_id"`
	ReleaseID   string     `json:"release_id"`
	Name        string     `json:"name"`
	SizeBytes   *int64     `json:"size_bytes,omitempty"`
	FirstSeenAt time.Time  `json:"first_seen_at"`
	NotifiedAt  *time.Time `json:"notified_at,omitempty"`
}
