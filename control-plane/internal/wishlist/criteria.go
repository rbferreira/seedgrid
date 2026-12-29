// Package wishlist decides whether a release from a tracker's catalog meets what the
// operator asked of a wishlist movie (ADR-049) and persists the Cluster's list items
// (store.go). The evaluation (criteria/match/news) is pure: no database and no network —
// querying the trackers and downloading is the Worker's job, in another layer.
package wishlist

import (
	"errors"
	"fmt"
	"strings"
)

// Audio modes that can be required (Criteria.Audio); "any" does not look at the release name.
const (
	AudioAny       = "any"
	AudioDubbed    = "dubbed"
	AudioSubtitled = "subtitled"
)

// Criteria are the conditions a release has to meet (ADR-049). The zero of each field means
// "no restriction" — except AllowLowQuality, whose zero refuses a bad source.
type Criteria struct {
	MinResolution   string   `json:"min_resolution,omitempty"` // "", "480p", "720p", "1080p", "2160p"
	MaxResolution   string   `json:"max_resolution,omitempty"`
	MinSizeBytes    int64    `json:"min_size_bytes,omitempty"`
	MaxSizeBytes    int64    `json:"max_size_bytes,omitempty"`
	Audio           string   `json:"audio,omitempty"`             // "", "any", "dubbed", "subtitled"
	Types           []string `json:"types,omitempty"`             // release.Info.Type labels ("Remux", "WEB-DL", "WEBRip", "HDTV", "Encode"…); empty = all
	AllowLowQuality bool     `json:"allow_low_quality,omitempty"` // true accepts CAM/TS/SAMPLE… in the name; the zero refuses
	MinSeeders      int      `json:"min_seeders,omitempty"`
	TrackerIDs      []string `json:"tracker_ids,omitempty"` // empty = all the Cluster's trackers
}

// resolutionRank orders the known resolution scale; 0 = unknown.
func resolutionRank(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "360p":
		return 1
	case "480p":
		return 2
	case "576p":
		return 3
	case "720p":
		return 4
	case "1080p":
		return 5
	case "2160p":
		return 6
	case "4320p":
		return 7
	}
	return 0
}

// Normalize trims spaces, lowercases the closed vocabulary (resolution, audio), turns empty
// audio into "any" and removes empty/duplicate list entries. It returns new lists — the
// receiver is not changed.
func (c Criteria) Normalize() Criteria {
	c.MinResolution = strings.ToLower(strings.TrimSpace(c.MinResolution))
	c.MaxResolution = strings.ToLower(strings.TrimSpace(c.MaxResolution))
	c.Audio = strings.ToLower(strings.TrimSpace(c.Audio))
	if c.Audio == "" {
		c.Audio = AudioAny
	}
	c.Types = cleanList(c.Types, true)
	// Canonical spelling of the known types ("web dl" → "WEB-DL"): the same criterion has to
	// compare equal and be stored equal, however it arrives. An unknown one stays as it came,
	// for Validate to point it out.
	for i, t := range c.Types {
		if canon := canonicalType(t); canon != "" {
			c.Types[i] = canon
		}
	}
	c.Types = cleanList(c.Types, true)
	c.TrackerIDs = cleanList(c.TrackerIDs, false)
	return c
}

// cleanList trims each entry, drops the empty ones and removes duplicates keeping the first
// occurrence. fold: deduplicate ignoring case (type labels are compared that way).
func cleanList(in []string, fold bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		key := s
		if fold {
			key = strings.ToLower(s)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s)
	}
	return out
}

// Validate refuses incoherent criteria, one error per problem (errors.Join), so the operator
// can fix them all at once.
func (c Criteria) Validate() error {
	c = c.Normalize()
	var errs []error
	if c.MinResolution != "" && resolutionRank(c.MinResolution) == 0 {
		errs = append(errs, fmt.Errorf("invalid minimum resolution: %q", c.MinResolution))
	}
	if c.MaxResolution != "" && resolutionRank(c.MaxResolution) == 0 {
		errs = append(errs, fmt.Errorf("invalid maximum resolution: %q", c.MaxResolution))
	}
	if resolutionRank(c.MinResolution) > 0 && resolutionRank(c.MaxResolution) > 0 &&
		resolutionRank(c.MinResolution) > resolutionRank(c.MaxResolution) {
		errs = append(errs, fmt.Errorf("minimum resolution %s is above the maximum %s", c.MinResolution, c.MaxResolution))
	}
	if c.MinSizeBytes < 0 {
		errs = append(errs, fmt.Errorf("negative minimum size: %d", c.MinSizeBytes))
	}
	if c.MaxSizeBytes < 0 {
		errs = append(errs, fmt.Errorf("negative maximum size: %d", c.MaxSizeBytes))
	}
	if c.MinSizeBytes > 0 && c.MaxSizeBytes > 0 && c.MinSizeBytes > c.MaxSizeBytes {
		errs = append(errs, fmt.Errorf("minimum size %d is above the maximum %d", c.MinSizeBytes, c.MaxSizeBytes))
	}
	switch c.Audio {
	case AudioAny, AudioDubbed, AudioSubtitled:
	default:
		errs = append(errs, fmt.Errorf("invalid audio: %q (use any, dubbed or subtitled)", c.Audio))
	}
	// A type outside the list would never match any release: the item would wait forever
	// without saying why.
	for _, t := range c.Types {
		if canonicalType(t) == "" {
			errs = append(errs, fmt.Errorf("unknown release type: %q (use %s)", t, strings.Join(knownTypes, ", ")))
		}
	}
	if c.MinSeeders < 0 {
		errs = append(errs, fmt.Errorf("negative minimum seeders: %d", c.MinSeeders))
	}
	return errors.Join(errs...)
}
