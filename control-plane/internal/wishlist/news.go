package wishlist

// NewReleases splits, in input order, the releases of `current` that are not yet in `seen`
// (the key is TrackerID + ID): those that match the criteria and the refused ones. A refusal
// only for seeders is left out of both lists: the number changes on its own, and the release
// is evaluated again on the next pass. Empty criteria accept everything. Inputs are not
// changed.
func NewReleases(c Criteria, current []Release, seen []SeenRelease) (matching []Release, refused []Rejection) {
	// Composite key: the same numeric id exists on different trackers and each one is a
	// distinct release — only the pair (tracker, id) identifies an already seen release.
	type key struct{ trackerID, releaseID string }
	known := make(map[key]bool, len(seen))
	for _, s := range seen {
		known[key{s.TrackerID, s.ReleaseID}] = true
	}
	for _, r := range current {
		k := key{r.TrackerID, r.ID}
		if known[k] {
			continue
		}
		// The query may bring the same pair twice (overlapping pages); mark it as seen so only
		// the first one gets out.
		known[k] = true
		if ok, rej := Evaluate(c, r); ok {
			matching = append(matching, r)
		} else if rej.Reason != ReasonSeeders {
			refused = append(refused, rej)
		}
	}
	return matching, refused
}
