package wishlist

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/rbferreira/seedgrid/control-plane/internal/release"
	"github.com/rbferreira/seedgrid/control-plane/internal/unit3d"
)

// Release is an item of a tracker's catalog, reduced to what the evaluation needs.
type Release struct {
	TrackerID  string
	ID         string // release id on the tracker
	Name       string
	Category   string // category name on the tracker ("Movies"…)
	CategoryID int
	Type       string // type as the tracker returns it; may be empty
	Resolution string // as the tracker returns it; may be empty
	Year       int    // the tracker's release_year; 0 if absent
	TMDBID     int    // 0 if the tracker did not say
	SizeBytes  int64
	Seeders    int

	// DownloadLink is the .torrent link that came with the listing (UNIT3D:
	// BrowseResult.Links[it.ID], already with the passkey). Empty = the adapter fetches by id.
	// Only the server uses it — it never goes to the Portal, log, last_detail, database or
	// notification.
	DownloadLink string `json:"-"`
}

// FromBrowseItem converts a UNIT3D catalog item. downloadLink is the .torrent link from the
// listing (BrowseResult.Links[it.ID]); empty when the tracker did not return it.
func FromBrowseItem(trackerID string, it unit3d.BrowseItem, downloadLink string) Release {
	return Release{
		TrackerID:    trackerID,
		ID:           it.ID,
		Name:         it.Name,
		Category:     it.Category,
		CategoryID:   it.CategoryID,
		Type:         it.Type,
		Resolution:   it.Resolution,
		Year:         it.Year,
		TMDBID:       it.TMDB,
		SizeBytes:    it.Size,
		Seeders:      it.Seeders,
		DownloadLink: downloadLink,
	}
}

// Rejection groups (stable codes; the specific case goes in Rejection.Code).
const (
	ReasonQuality    = "quality"
	ReasonResolution = "resolution"
	ReasonSize       = "size"
	ReasonAudio      = "audio"
	ReasonType       = "type"
	ReasonSeeders    = "seeders"
	ReasonTracker    = "tracker"
)

// reLowQuality matches bad source markers as whole words. The boundaries are explicit
// (^|[^a-zA-Z0-9]) because \b in Go treats "_" as part of the word and "Movie_2024_HDCAM_x264"
// would slip through.
var reLowQuality = regexp.MustCompile(`(?i)(^|[^a-zA-Z0-9])(CAMRIP|HDCAM|HDTS|TELESYNC|HDTC|TELECINE|DVDSCR|SCREENER|SAMPLE|TRAILER|CAM|TS|TC|SCR)($|[^a-zA-Z0-9])`)

// reReleaseGroup matches the release group at the end of the name ("-GRP", with an optional
// extension). There are groups called TS, SCR and CAM: "Movie.2012.1080p.BluRay.x264-TS" is a
// BluRay by the group TS, not a telesync. The bad source marker sits in the MIDDLE of the name
// ("Movie.2024.TS.x264-GRP"), so the group is removed before looking for it.
var reReleaseGroup = regexp.MustCompile(`-[A-Za-z0-9]+(\.[A-Za-z0-9]{2,4})?$`)

// lowQualityMarker returns the bad source marker in the name, or "" if there is none.
func lowQualityMarker(name string) string {
	body := reReleaseGroup.ReplaceAllString(strings.TrimSpace(name), "")
	if m := reLowQuality.FindStringSubmatch(body); m != nil {
		return m[2]
	}
	return ""
}

// knownTypes are the release types the criteria accept, in canonical spelling.
var knownTypes = []string{"Full Disc", "Remux", "Encode", "WEB-DL", "WEBRip", "HDTV"}

// canonicalType returns the canonical spelling of a type, comparing without case, spaces,
// hyphens and dots ("web dl", "WEB-DL", "Webdl" → "WEB-DL"); "" if unknown.
func canonicalType(s string) string {
	key := typeKey(s)
	if key == "" {
		return ""
	}
	for _, t := range knownTypes {
		if typeKey(t) == key {
			return t
		}
	}
	return ""
}

func typeKey(s string) string {
	return strings.NewReplacer(" ", "", "-", "", ".", "", "_", "").Replace(strings.ToLower(strings.TrimSpace(s)))
}

// releaseType is the release's type. The tracker's `type` field rules: it is chosen by the
// uploader, from a closed list of the site. The name is only used when the tracker does not
// say or uses a label outside the list — the name parser does not tell a full disc apart and
// calls any name with "BluRay" an Encode.
func releaseType(r Release) string {
	if t := canonicalType(r.Type); t != "" {
		return t
	}
	return canonicalType(release.Parse(normalizeName(r.Name)).Type)
}

// normalizeName replaces "_" with "." before handing the name to the release package: its
// regexps use \b and "_" counts as a word character in Go, so "Movie_2024_720p_DUAL" was
// not recognized. The release package does not change.
func normalizeName(name string) string {
	return strings.ReplaceAll(name, "_", ".")
}

// Rejection is a release that did not match, with the reason as data (ADR-041).
type Rejection struct {
	Release Release
	Reason  string         // group: one of the Reason*
	Code    string         // the specific case, one of the Code*
	Params  map[string]any // the data of the case (ADR-041)
	Detail  string         // English fallback
}

// Rejection codes: what the reader's sentence is built from.
const (
	CodeTrackerNotChosen  = "tracker_not_chosen"
	CodeLowQuality        = "low_quality" // marker
	CodeResolutionUnknown = "resolution_unknown"
	CodeResolutionBelow   = "resolution_below" // resolution, min
	CodeResolutionAbove   = "resolution_above" // resolution, max
	CodeSizeUnknown       = "size_unknown"
	CodeSizeBelow         = "size_below" // size_bytes, min_bytes
	CodeSizeAbove         = "size_above" // size_bytes, max_bytes
	CodeAudioNotDubbed    = "audio_not_dubbed"
	CodeAudioNotSubtitled = "audio_not_subtitled"
	CodeTypeUnknown       = "type_unknown"
	CodeTypeNotAccepted   = "type_not_accepted" // type
	CodeTooFewSeeders     = "too_few_seeders"   // seeders, min
)

// gib formats bytes in GiB with one decimal place — the unit the operator sees in the refusal
// sentences.
func gib(b int64) string {
	return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
}

// Evaluate tells whether the release meets the criteria. When it does not, it returns the
// FIRST reason, in this order: tracker, quality, resolution, size, audio, type, seeders.
func Evaluate(c Criteria, r Release) (bool, Rejection) {
	c = c.Normalize()
	reject := func(reason, code string, params map[string]any, detail string) (bool, Rejection) {
		return false, Rejection{Release: r, Reason: reason, Code: code, Params: params, Detail: detail}
	}

	if len(c.TrackerIDs) > 0 && !slices.Contains(c.TrackerIDs, r.TrackerID) {
		return reject(ReasonTracker, CodeTrackerNotChosen, nil, "tracker not among the chosen ones")
	}

	if !c.AllowLowQuality {
		if marker := lowQualityMarker(r.Name); marker != "" {
			return reject(ReasonQuality, CodeLowQuality, map[string]any{"marker": marker}, fmt.Sprintf("low quality source (%s)", marker))
		}
	}

	if c.MinResolution != "" || c.MaxResolution != "" {
		// The tracker field varies per site; when empty or off the scale, the release name is
		// the source (same parser as Explore).
		res := r.Resolution
		if resolutionRank(res) == 0 {
			res = release.ParseResolution(normalizeName(r.Name))
		}
		rank := resolutionRank(res)
		switch {
		case rank == 0:
			return reject(ReasonResolution, CodeResolutionUnknown, nil, "resolution not identified")
		case c.MinResolution != "" && rank < resolutionRank(c.MinResolution):
			return reject(ReasonResolution, CodeResolutionBelow, map[string]any{"resolution": res, "min": c.MinResolution}, fmt.Sprintf("resolution %s is below the minimum %s", res, c.MinResolution))
		case c.MaxResolution != "" && rank > resolutionRank(c.MaxResolution):
			return reject(ReasonResolution, CodeResolutionAbove, map[string]any{"resolution": res, "max": c.MaxResolution}, fmt.Sprintf("resolution %s is above the maximum %s", res, c.MaxResolution))
		}
	}

	// Unknown size is ALWAYS a refusal: Pick chooses the smallest, and a release without a
	// size would beat all the others (ADR-049).
	if r.SizeBytes <= 0 {
		return reject(ReasonSize, CodeSizeUnknown, nil, "unknown size")
	}
	if c.MinSizeBytes > 0 || c.MaxSizeBytes > 0 {
		switch {
		case c.MinSizeBytes > 0 && r.SizeBytes < c.MinSizeBytes:
			return reject(ReasonSize, CodeSizeBelow, map[string]any{"size_bytes": r.SizeBytes, "min_bytes": c.MinSizeBytes}, fmt.Sprintf("size %s is below the minimum %s", gib(r.SizeBytes), gib(c.MinSizeBytes)))
		case c.MaxSizeBytes > 0 && r.SizeBytes > c.MaxSizeBytes:
			return reject(ReasonSize, CodeSizeAbove, map[string]any{"size_bytes": r.SizeBytes, "max_bytes": c.MaxSizeBytes}, fmt.Sprintf("size %s is above the maximum %s", gib(r.SizeBytes), gib(c.MaxSizeBytes)))
		}
	}

	// Audio and subtitles come from the NAME: the tracker API does not return the tracks
	// (ADR-049).
	switch c.Audio {
	case AudioDubbed:
		if !slices.Contains(release.ParseAudioLangs(normalizeName(r.Name)), "PT-BR DUB") {
			return reject(ReasonAudio, CodeAudioNotDubbed, nil, "no Brazilian Portuguese dub identified in the name")
		}
	case AudioSubtitled:
		if !slices.Contains(release.ParseSubtitleLangs(normalizeName(r.Name)), "PT-BR LEG") {
			return reject(ReasonAudio, CodeAudioNotSubtitled, nil, "no Brazilian Portuguese subtitles identified in the name")
		}
	}

	if len(c.Types) > 0 {
		typ := releaseType(r)
		if typ == "" {
			return reject(ReasonType, CodeTypeUnknown, nil, "type not identified")
		}
		accepted := false
		for _, t := range c.Types {
			if strings.EqualFold(t, typ) {
				accepted = true
				break
			}
		}
		if !accepted {
			return reject(ReasonType, CodeTypeNotAccepted, map[string]any{"type": typ}, fmt.Sprintf("type %s is not among the accepted ones", typ))
		}
	}

	if r.Seeders < c.MinSeeders {
		return reject(ReasonSeeders, CodeTooFewSeeders, map[string]any{"seeders": r.Seeders, "min": c.MinSeeders}, fmt.Sprintf("%d seeders, minimum %d", r.Seeders, c.MinSeeders))
	}
	return true, Rejection{}
}

// SameWork tells whether the release can be the item's movie (ADR-049). The TMDB id alone is
// not enough: uploaders get the id wrong on remakes and namesakes, and the TMDB integer
// repeats between movie and series. Rules:
// - r.TMDBID has to be the item's (0 or different → false);
// - if the item and the release have a year (> 0), they cannot differ by more than 1;
// - a release with a series mark in its name (season/episode) → false.
// Pick and NewReleases do NOT call SameWork: the caller filters, before evaluating.
func SameWork(itemTMDBID, itemYear int, r Release) bool {
	if r.TMDBID == 0 || r.TMDBID != itemTMDBID {
		return false
	}
	if itemYear > 0 && r.Year > 0 {
		diff := itemYear - r.Year
		if diff < 0 {
			diff = -diff
		}
		if diff > 1 {
			return false
		}
	}
	return !release.Parse(normalizeName(r.Name)).IsTV
}

// better orders two releases that match: smaller size first; on a tie, more seeders; then
// ascending TrackerID and ID — the deterministic tie break of ADR-049.
func better(a, b Release) bool {
	if a.SizeBytes != b.SizeBytes {
		return a.SizeBytes < b.SizeBytes
	}
	if a.Seeders != b.Seeders {
		return a.Seeders > b.Seeders
	}
	if a.TrackerID != b.TrackerID {
		return a.TrackerID < b.TrackerID
	}
	return a.ID < b.ID
}

// Pick chooses, among the releases that match, the SMALLEST one (ADR-049). Size tie: more
// seeders; then TrackerID and ID in ascending order. best == nil when none matches. rejected
// holds the refused ones in input order.
func Pick(c Criteria, releases []Release) (*Release, []Rejection) {
	var best *Release
	var rejected []Rejection
	for _, r := range releases {
		ok, rej := Evaluate(c, r)
		if !ok {
			rejected = append(rejected, rej)
			continue
		}
		if best == nil || better(r, *best) {
			best = &r
		}
	}
	return best, rejected
}

// reasonOrder lists the reasons in the order Evaluate tests them, with the summary label.
var reasonOrder = []struct{ reason, label string }{
	{ReasonTracker, "outside the chosen trackers"},
	{ReasonQuality, "cinema recording or sample"},
	{ReasonResolution, "resolution out of range"},
	{ReasonSize, "size out of range"},
	{ReasonAudio, "without the requested audio"},
	{ReasonType, "type not accepted"},
	{ReasonSeeders, "seeders below the minimum"},
}

// closest returns the refusal of the release that got furthest in the evaluation: it is the
// one that shows the operator which criterion kept it from being downloaded. rejected cannot
// be empty.
func closest(rejected []Rejection) Rejection {
	rank := func(rej Rejection) int {
		return slices.IndexFunc(reasonOrder, func(o struct{ reason, label string }) bool { return o.reason == rej.Reason })
	}
	return slices.MaxFunc(rejected, func(a, b Rejection) int { return rank(a) - rank(b) })
}

// rejectionCounts is how many releases each rejection group refused (the params of no_match).
func rejectionCounts(rejected []Rejection) map[string]int {
	counts := map[string]int{}
	for _, rej := range rejected {
		counts[rej.Reason]++
	}
	return counts
}

// Summary sums up, in one English sentence, why nothing was downloaded.
func Summary(total int, rejected []Rejection) string {
	if total == 0 {
		return "no release of this movie in the trackers' catalog"
	}
	// With no refusals there is nothing to sum up (it should not be called like that); better
	// empty than a truncated sentence.
	if len(rejected) == 0 {
		return ""
	}
	counts := rejectionCounts(rejected)
	var parts []string
	for _, o := range reasonOrder {
		if n := counts[o.reason]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, o.label))
		}
	}
	noun := "releases"
	if total == 1 {
		noun = "release"
	}
	return fmt.Sprintf("%d %s in the catalog, none matches: %s", total, noun, strings.Join(parts, "; "))
}
