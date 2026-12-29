package wishlist

import (
	"reflect"
	"testing"
)

func TestNewReleases(t *testing.T) {
	r1 := Release{TrackerID: "t1", ID: "1", Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30, Seeders: 3}
	r2 := Release{TrackerID: "t1", ID: "2", Name: "Movie.2024.2160p.WEB-DL-GRP", SizeBytes: 20 << 30, Seeders: 1}
	r3 := Release{TrackerID: "t1", ID: "3", Name: "Movie.2024.720p.WEB-DL-GRP", SizeBytes: 8 << 30, Seeders: 0}
	otherTracker := Release{TrackerID: "t2", ID: "1", Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30, Seeders: 3}

	cases := []struct {
		name    string
		c       Criteria
		current []Release
		seen    []SeenRelease
		want    []Release
	}{
		{"already seen does not come back", Criteria{}, []Release{r1, r2},
			[]SeenRelease{{ItemID: "i1", TrackerID: "t1", ReleaseID: "1"}}, []Release{r2}},
		{"same id on another tracker is new", Criteria{}, []Release{otherTracker},
			[]SeenRelease{{ItemID: "i1", TrackerID: "t1", ReleaseID: "1"}}, []Release{otherTracker}},
		{"criteria filter the new one out of range", Criteria{MaxSizeBytes: 10 << 30}, []Release{r2, r1}, nil, []Release{r1}},
		{"empty criteria return every unseen one", Criteria{}, []Release{r1, r2, r3},
			[]SeenRelease{{ItemID: "i1", TrackerID: "t1", ReleaseID: "2"}}, []Release{r1, r3}},
		{"input order preserved", Criteria{}, []Release{r3, r1, r2}, nil, []Release{r3, r1, r2}},
		{"duplicate in current comes out once", Criteria{}, []Release{r1, r1, r2}, nil, []Release{r1, r2}},
		{"empty seen returns the matching ones", Criteria{MinSeeders: 2}, []Release{r3, r1}, nil, []Release{r1}},
		{"nothing new", Criteria{}, []Release{r1},
			[]SeenRelease{{ItemID: "i1", TrackerID: "t1", ReleaseID: "1"}}, nil},
	}
	for _, tc := range cases {
		got, _ := NewReleases(tc.c, tc.current, tc.seen)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: NewReleases() = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// New refused ones come out with the reason; already seen does not come back, and a refusal
// only for seeders is left out (the number changes on its own: it would be a "not downloaded"
// notice minutes before the download).
func TestNewReleasesRejected(t *testing.T) {
	c := Criteria{MaxSizeBytes: 10 << 30, MinSeeders: 1}
	big := Release{TrackerID: "t1", ID: "1", Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 11 << 30, Seeders: 5}
	seenOne := Release{TrackerID: "t1", ID: "2", Name: "Movie.2024.1080p.WEB-DL-OUT", SizeBytes: 12 << 30, Seeders: 5}
	noSeed := Release{TrackerID: "t1", ID: "3", Name: "Movie.2024.1080p.WEB-DL-NEW", SizeBytes: 5 << 30}
	matching, refused := NewReleases(c, []Release{big, seenOne, noSeed, big},
		[]SeenRelease{{ItemID: "i1", TrackerID: "t1", ReleaseID: "2"}})
	if len(matching) != 0 {
		t.Errorf("matching = %+v, want none", matching)
	}
	if len(refused) != 1 || refused[0].Release.ID != "1" || refused[0].Reason != ReasonSize {
		t.Errorf("refused = %+v, want only release 1, for size", refused)
	}
}

func TestNewReleasesKeepsInputs(t *testing.T) {
	current := []Release{
		{TrackerID: "t1", ID: "1", Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30},
		{TrackerID: "t1", ID: "2", Name: "Movie.2024.720p.WEB-DL-GRP", SizeBytes: 2 << 30},
	}
	seen := []SeenRelease{{ItemID: "i1", TrackerID: "t1", ReleaseID: "1"}}
	beforeCurrent := append([]Release(nil), current...)
	beforeSeen := append([]SeenRelease(nil), seen...)
	got, _ := NewReleases(Criteria{MaxSizeBytes: 10 << 30}, current, seen)
	if len(got) != 1 {
		t.Fatalf("NewReleases() returned %d, want 1", len(got))
	}
	got[0].Seeders = 999
	if !reflect.DeepEqual(current, beforeCurrent) || !reflect.DeepEqual(seen, beforeSeen) {
		t.Errorf("NewReleases changed the inputs: %+v / %+v", current, seen)
	}
}
