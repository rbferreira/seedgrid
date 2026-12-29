package wishlist

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/rbferreira/seedgrid/control-plane/internal/unit3d"
)

func TestEvaluate(t *testing.T) {
	cases := []struct {
		name       string
		c          Criteria
		r          Release
		wantOK     bool
		wantReason string
		wantDetail string // optional part of the sentence
	}{
		{"empty criteria accept everything", Criteria{}, Release{TrackerID: "t1", ID: "1", Name: "Movie.2024.1080p.WEB-DL.x264-GRP", SizeBytes: 5 << 30, Seeders: 3}, true, "", ""},
		{"tracker outside the list", Criteria{TrackerIDs: []string{"t1"}}, Release{TrackerID: "t2", Name: "Movie.2024.1080p.WEB-DL-GRP"}, false, ReasonTracker, ""},
		{"tracker in the list", Criteria{TrackerIDs: []string{"t1", "t2"}}, Release{TrackerID: "t2", Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"resolution from the name when the field is empty", Criteria{MinResolution: "1080p"}, Release{Name: "Movie.2024.1080p.WEB-DL.DUAL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"field off the scale falls back to the name", Criteria{MinResolution: "1080p"}, Release{Resolution: "Full HD", Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"4K in the name counts as 2160p", Criteria{MinResolution: "2160p"}, Release{Name: "Movie.2024.4K.WEB-DL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"below the minimum", Criteria{MinResolution: "1080p"}, Release{Resolution: "720p", Name: "Movie.2024.720p.WEB-DL-GRP"}, false, ReasonResolution, "below the minimum 1080p"},
		{"above the maximum", Criteria{MaxResolution: "1080p"}, Release{Resolution: "2160p", Name: "Movie.2024.2160p.WEB-DL-GRP"}, false, ReasonResolution, "above the maximum 1080p"},
		{"unknown resolution with a limit", Criteria{MinResolution: "720p"}, Release{Name: "Movie.2024.WEB-DL-GRP"}, false, ReasonResolution, "resolution not identified"},
		{"without a limit resolution is not required", Criteria{}, Release{Name: "Movie.2024.WEB-DL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"unknown size without a limit", Criteria{}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 0}, false, ReasonSize, "unknown size"},
		{"unknown size with a limit", Criteria{MaxSizeBytes: 10 << 30}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 0}, false, ReasonSize, "unknown size"},
		{"size above the maximum", Criteria{MaxSizeBytes: 10 << 30}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 20 << 30}, false, ReasonSize, "20.0 GiB is above the maximum 10.0 GiB"},
		{"size below the minimum", Criteria{MinSizeBytes: 5 << 30}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 1 << 30}, false, ReasonSize, "1.0 GiB is below the minimum 5.0 GiB"},
		{"HDCAM refused by default", Criteria{}, Release{Name: "Movie.2024.1080p.HDCAM.x264-GRP", SizeBytes: 5 << 30}, false, ReasonQuality, "low quality source (HDCAM)"},
		{"TS with underscore refused", Criteria{}, Release{Name: "Movie_2024_TS_1080p", SizeBytes: 5 << 30}, false, ReasonQuality, "low quality source (TS)"},
		{"SAMPLE refused", Criteria{}, Release{Name: "Movie.2024.SAMPLE.mkv", SizeBytes: 5 << 30}, false, ReasonQuality, "low quality source (SAMPLE)"},
		{"clean WEB-DL accepted", Criteria{}, Release{Name: "Movie.2024.1080p.WEB-DL.DUAL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"Camelot is not CAM", Criteria{}, Release{Name: "Camelot.1967.1080p.BluRay", SizeBytes: 5 << 30}, true, "", ""},
		{"Scream is not SCR", Criteria{}, Release{Name: "Scream.1996.1080p", SizeBytes: 5 << 30}, true, "", ""},
		{"Tsotsi is not TS", Criteria{}, Release{Name: "Tsotsi.2005.1080p", SizeBytes: 5 << 30}, true, "", ""},
		{"Its is not TS", Criteria{}, Release{Name: "Its.a.Wonderful.Life.1946.1080p", SizeBytes: 5 << 30}, true, "", ""},
		{"AllowLowQuality accepts HDCAM", Criteria{AllowLowQuality: true}, Release{Name: "Movie.2024.1080p.HDCAM.x264-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"order: quality before resolution", Criteria{MinResolution: "2160p"}, Release{Name: "Movie.2024.1080p.HDCAM.x264-GRP", SizeBytes: 5 << 30}, false, ReasonQuality, ""},
		{"order: tracker before quality", Criteria{TrackerIDs: []string{"t1"}}, Release{TrackerID: "t2", Name: "Movie.2024.1080p.HDCAM.x264-GRP", SizeBytes: 5 << 30}, false, ReasonTracker, ""},
		{"underscore does not hide resolution and subtitles", Criteria{MinResolution: "720p", Audio: AudioSubtitled}, Release{Name: "Movie_2024_720p_LEGENDADO", SizeBytes: 5 << 30}, true, "", ""},
		{"underscore does not hide the dub", Criteria{Audio: AudioDubbed}, Release{Name: "Movie_2024_1080p_DUAL_WEB-DL", SizeBytes: 5 << 30}, true, "", ""},
		{"dubbed accepts DUAL", Criteria{Audio: AudioDubbed}, Release{Name: "Movie.2024.1080p.WEB-DL.DUAL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"dubbed accepts DUBLADO", Criteria{Audio: AudioDubbed}, Release{Name: "Movie.2024.1080p.WEB-DL.DUBLADO-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"dubbed refuses without a marker", Criteria{Audio: AudioDubbed}, Release{Name: "Movie.2024.1080p.WEB-DL.x264-GRP", SizeBytes: 5 << 30}, false, ReasonAudio, ""},
		{"subtitled accepts LEG", Criteria{Audio: AudioSubtitled}, Release{Name: "Movie.2024.1080p.WEB-DL.LEG-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"subtitled accepts LEGENDADO", Criteria{Audio: AudioSubtitled}, Release{Name: "Movie.2024.1080p.WEB-DL.LEGENDADO-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"subtitled refuses without a marker", Criteria{Audio: AudioSubtitled}, Release{Name: "Movie.2024.1080p.WEB-DL.DUAL-GRP", SizeBytes: 5 << 30}, false, ReasonAudio, ""},
		{"any ignores audio", Criteria{Audio: AudioAny}, Release{Name: "Movie.2024.1080p.WEB-DL.x264-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"accepted type", Criteria{Types: []string{"WEB-DL"}}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"accepted type ignoring case", Criteria{Types: []string{"web-dl"}}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30}, true, "", ""},
		{"type not accepted", Criteria{Types: []string{"Remux"}}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30}, false, ReasonType, ""},
		{"unknown type", Criteria{Types: []string{"WEB-DL"}}, Release{Name: "Movie.2024.1080p-GRP", SizeBytes: 5 << 30}, false, ReasonType, "type not identified"},
		{"tracker type when the name has no marker", Criteria{Types: []string{"WEB-DL"}}, Release{Name: "Movie.2024.1080p-GRP", Type: "WEB-DL", SizeBytes: 5 << 30}, true, "", ""},
		// The tracker's `type` field rules over the name: the name parser calls any "BluRay"
		// an Encode and does not know full discs.
		{"tracker type takes precedence over the name's", Criteria{Types: []string{"Remux"}}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", Type: "Remux", SizeBytes: 5 << 30}, true, "", ""},
		{"full disc comes from the tracker", Criteria{Types: []string{"Full Disc"}}, Release{Name: "Movie.2024.1080p.BluRay.AVC-GRP", Type: "Full Disc", SizeBytes: 40 << 30}, true, "", ""},
		{"full disc refused when only Encode is accepted", Criteria{Types: []string{"Encode"}}, Release{Name: "Movie.2024.1080p.BluRay.AVC-GRP", Type: "Full Disc", SizeBytes: 40 << 30}, false, ReasonType, "type Full Disc is not among the accepted ones"},
		{"tracker type outside the list falls back to the name", Criteria{Types: []string{"WEB-DL"}}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", Type: "Outros", SizeBytes: 5 << 30}, true, "", ""},
		{"spelling of the type does not matter", Criteria{Types: []string{"web dl"}}, Release{Name: "Movie.2024.1080p-GRP", Type: "WEB-DL", SizeBytes: 5 << 30}, true, "", ""},
		// A release group named like a marker is not a bad source: the marker sits in the
		// middle.
		{"group TS is not a telesync", Criteria{}, Release{Name: "Movie.2012.1080p.BluRay.x264-TS", SizeBytes: 5 << 30}, true, "", ""},
		{"group SCR with extension is not a screener", Criteria{}, Release{Name: "Movie.2017.720p.WEB-DL.H264-SCR.mkv", SizeBytes: 5 << 30}, true, "", ""},
		{"telesync in the middle with a group", Criteria{}, Release{Name: "Movie.2024.TS.x264-GRP", SizeBytes: 5 << 30}, false, ReasonQuality, "low quality source (TS)"},
		{"seeders below the minimum", Criteria{MinSeeders: 5}, Release{Name: "Movie.2024.1080p.WEB-DL-GRP", SizeBytes: 5 << 30, Seeders: 3}, false, ReasonSeeders, ""},
		{"order: resolution before audio", Criteria{MinResolution: "1080p", Audio: AudioDubbed}, Release{Name: "Movie.2024.720p.WEB-DL.x264-GRP"}, false, ReasonResolution, ""},
		{"order: tracker before resolution", Criteria{TrackerIDs: []string{"t1"}, MinResolution: "1080p"}, Release{TrackerID: "t2", Resolution: "720p", Name: "Movie.2024.720p.WEB-DL-GRP"}, false, ReasonTracker, ""},
	}
	for _, tc := range cases {
		ok, rej := Evaluate(tc.c, tc.r)
		if ok != tc.wantOK {
			t.Errorf("%s: Evaluate() ok = %v, want %v (rej %+v)", tc.name, ok, tc.wantOK, rej)
			continue
		}
		if ok {
			continue
		}
		if rej.Reason != tc.wantReason {
			t.Errorf("%s: Reason = %q, want %q", tc.name, rej.Reason, tc.wantReason)
		}
		if tc.wantDetail != "" && !strings.Contains(rej.Detail, tc.wantDetail) {
			t.Errorf("%s: Detail = %q, want it to contain %q", tc.name, rej.Detail, tc.wantDetail)
		}
		if !reflect.DeepEqual(rej.Release, tc.r) {
			t.Errorf("%s: Rejection.Release = %+v, want %+v", tc.name, rej.Release, tc.r)
		}
	}
}

func TestPick(t *testing.T) {
	cases := []struct {
		name            string
		c               Criteria
		in              []Release
		wantBestID      string // "" = none matches
		wantBestTracker string
		wantRejectedIDs []string // in input order
	}{
		{"smallest size among the matching ones", Criteria{MinResolution: "1080p"}, []Release{
			{ID: "1", Resolution: "1080p", SizeBytes: 8 << 30, Seeders: 2},
			{ID: "2", Resolution: "1080p", SizeBytes: 4 << 30, Seeders: 1},
		}, "2", "", nil},
		{"size tie goes to more seeders", Criteria{}, []Release{
			{ID: "1", SizeBytes: 4 << 30, Seeders: 2},
			{ID: "2", SizeBytes: 4 << 30, Seeders: 9},
		}, "2", "", nil},
		{"full tie goes to the smaller ID", Criteria{}, []Release{
			{TrackerID: "t1", ID: "2", SizeBytes: 4 << 30, Seeders: 5},
			{TrackerID: "t1", ID: "1", SizeBytes: 4 << 30, Seeders: 5},
		}, "1", "t1", nil},
		{"size and seeders tie goes to the smaller TrackerID", Criteria{}, []Release{
			{TrackerID: "t2", ID: "1", SizeBytes: 4 << 30, Seeders: 5},
			{TrackerID: "t1", ID: "9", SizeBytes: 4 << 30, Seeders: 5},
		}, "9", "t1", nil},
		{"none matches", Criteria{MinResolution: "2160p"}, []Release{
			{ID: "1", Resolution: "1080p", SizeBytes: 8 << 30},
			{ID: "2", Resolution: "720p", SizeBytes: 2 << 30},
		}, "", "", []string{"1", "2"}},
		{"refused in input order", Criteria{MaxSizeBytes: 10 << 30}, []Release{
			{ID: "1", SizeBytes: 20 << 30},
			{ID: "2", SizeBytes: 5 << 30},
			{ID: "3", SizeBytes: 30 << 30},
		}, "2", "", []string{"1", "3"}},
		{"empty criteria accept everything and choose the smallest", Criteria{}, []Release{
			{ID: "1", SizeBytes: 9 << 30},
			{ID: "2", SizeBytes: 2 << 30},
		}, "2", "", nil},
		{"zero size does not beat the smallest", Criteria{}, []Release{
			{ID: "1", SizeBytes: 0, Seeders: 9},
			{ID: "2", SizeBytes: 4 << 30, Seeders: 1},
		}, "2", "", []string{"1"}},
	}
	for _, tc := range cases {
		best, rejected := Pick(tc.c, tc.in)
		if tc.wantBestID == "" {
			if best != nil {
				t.Errorf("%s: best = %+v, want nil", tc.name, best)
			}
		} else {
			if best == nil {
				t.Fatalf("%s: best = nil, want %q", tc.name, tc.wantBestID)
			}
			if best.ID != tc.wantBestID {
				t.Errorf("%s: best.ID = %q, want %q", tc.name, best.ID, tc.wantBestID)
			}
			if tc.wantBestTracker != "" && best.TrackerID != tc.wantBestTracker {
				t.Errorf("%s: best.TrackerID = %q, want %q", tc.name, best.TrackerID, tc.wantBestTracker)
			}
		}
		var gotIDs []string
		for _, rej := range rejected {
			if rej.Reason == "" || rej.Detail == "" {
				t.Errorf("%s: refusal without reason/sentence: %+v", tc.name, rej)
			}
			gotIDs = append(gotIDs, rej.Release.ID)
		}
		if !reflect.DeepEqual(gotIDs, tc.wantRejectedIDs) {
			t.Errorf("%s: refused = %v, want %v", tc.name, gotIDs, tc.wantRejectedIDs)
		}
	}
}

func TestPickKeepsInput(t *testing.T) {
	in := []Release{
		{TrackerID: "t1", ID: "1", SizeBytes: 8 << 30, Seeders: 2},
		{TrackerID: "t1", ID: "2", SizeBytes: 4 << 30, Seeders: 1},
	}
	before := append([]Release(nil), in...)
	best, _ := Pick(Criteria{}, in)
	if best == nil {
		t.Fatal("Pick() best = nil, want a release")
	}
	best.Seeders = 999
	if !reflect.DeepEqual(in, before) {
		t.Errorf("Pick changed the input: %+v, want %+v", in, before)
	}
}

func TestSummary(t *testing.T) {
	cases := []struct {
		name     string
		total    int
		rejected []Rejection
		want     string
	}{
		{"empty catalog", 0, nil, "no release of this movie in the trackers' catalog"},
		{"singular", 1, []Rejection{{Reason: ReasonSize}}, "1 release in the catalog, none matches: 1 size out of range"},
		{"plural with two reasons", 3, []Rejection{{Reason: ReasonSize}, {Reason: ReasonAudio}, {Reason: ReasonSize}},
			"3 releases in the catalog, none matches: 2 size out of range; 1 without the requested audio"},
		{"fixed order of the reasons", 7, []Rejection{
			{Reason: ReasonSeeders}, {Reason: ReasonType}, {Reason: ReasonAudio},
			{Reason: ReasonSize}, {Reason: ReasonResolution}, {Reason: ReasonQuality}, {Reason: ReasonTracker},
		}, "7 releases in the catalog, none matches: 1 outside the chosen trackers; 1 cinema recording or sample; " +
			"1 resolution out of range; 1 size out of range; 1 without the requested audio; 1 type not accepted; 1 seeders below the minimum"},
		{"total without refusals returns empty", 3, nil, ""},
	}
	for _, tc := range cases {
		if got := Summary(tc.total, tc.rejected); got != tc.want {
			t.Errorf("%s: Summary() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFromBrowseItem(t *testing.T) {
	it := unit3d.BrowseItem{
		ID: "42", Name: "Movie.2024.1080p.WEB-DL.DUAL-GRP", Category: "Movies", CategoryID: 1,
		Type: "WEB-DL", Resolution: "1080p", Year: 2024, TMDB: 123,
		Size: 5 << 30, Seeders: 7, Leechers: 4,
	}
	link := "https://tracker.example/torrent/download/42.abc?passkey=x"
	want := Release{
		TrackerID: "t1", ID: "42", Name: "Movie.2024.1080p.WEB-DL.DUAL-GRP",
		Category: "Movies", CategoryID: 1, Type: "WEB-DL", Resolution: "1080p",
		Year: 2024, TMDBID: 123, SizeBytes: 5 << 30, Seeders: 7,
		DownloadLink: link,
	}
	if got := FromBrowseItem("t1", it, link); !reflect.DeepEqual(got, want) {
		t.Errorf("FromBrowseItem() = %+v, want %+v", got, want)
	}
}

func TestSameWork(t *testing.T) {
	cases := []struct {
		name       string
		itemTMDBID int
		itemYear   int
		r          Release
		want       bool
	}{
		{"same id and year", 123, 2021, Release{TMDBID: 123, Year: 2021, Name: "Movie.2021.1080p.WEB-DL-GRP"}, true},
		{"different id", 123, 2021, Release{TMDBID: 456, Year: 2021, Name: "Movie.2021.1080p.WEB-DL-GRP"}, false},
		{"zero id on the release", 123, 2021, Release{TMDBID: 0, Year: 2021, Name: "Movie.2021.1080p.WEB-DL-GRP"}, false},
		{"neighbouring year accepted", 123, 2021, Release{TMDBID: 123, Year: 2022, Name: "Movie.2022.1080p.WEB-DL-GRP"}, true},
		{"remake of another year refused", 123, 1984, Release{TMDBID: 123, Year: 2021, Name: "Movie.2021.1080p.WEB-DL-GRP"}, false},
		{"missing year on the release accepted", 123, 2021, Release{TMDBID: 123, Year: 0, Name: "Movie.1080p.WEB-DL-GRP"}, true},
		{"missing year on the item accepted", 123, 0, Release{TMDBID: 123, Year: 2021, Name: "Movie.2021.1080p.WEB-DL-GRP"}, true},
		{"series mark refused", 123, 2021, Release{TMDBID: 123, Year: 2021, Name: "Movie.S01E02.1080p.WEB-DL-GRP"}, false},
		{"series with underscore refused", 123, 2021, Release{TMDBID: 123, Year: 2021, Name: "Movie_S01E02_1080p"}, false},
	}
	for _, tc := range cases {
		if got := SameWork(tc.itemTMDBID, tc.itemYear, tc.r); got != tc.want {
			t.Errorf("%s: SameWork() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Each refusal carries the code and the params the Portal and the notifications phrase.
func TestEvaluateRefusalCodes(t *testing.T) {
	const gib = int64(1 << 30)
	rel := func(name string, size int64) Release { return Release{Name: name, SizeBytes: size, Seeders: 1} }
	web := rel("Movie.2024.1080p.WEB-DL-GRP", 2*gib)
	for _, tc := range []struct {
		cr     Criteria
		rel    Release
		code   string
		params map[string]any
	}{
		{Criteria{TrackerIDs: []string{"other"}}, web, CodeTrackerNotChosen, nil},
		{Criteria{}, rel("Movie.2024.HDCAM-GRP", gib), CodeLowQuality, map[string]any{"marker": "HDCAM"}},
		{Criteria{MinResolution: "720p"}, rel("Movie.2024.WEB-DL-GRP", gib), CodeResolutionUnknown, nil},
		{Criteria{MinResolution: "2160p"}, web, CodeResolutionBelow, map[string]any{"resolution": "1080p", "min": "2160p"}},
		{Criteria{MaxResolution: "720p"}, web, CodeResolutionAbove, map[string]any{"resolution": "1080p", "max": "720p"}},
		{Criteria{MaxSizeBytes: gib}, rel("Movie.2024.1080p", 0), CodeSizeUnknown, nil},
		{Criteria{MinSizeBytes: 3 * gib}, web, CodeSizeBelow, map[string]any{"size_bytes": 2 * gib, "min_bytes": 3 * gib}},
		{Criteria{MaxSizeBytes: gib}, web, CodeSizeAbove, map[string]any{"size_bytes": 2 * gib, "max_bytes": gib}},
		{Criteria{Audio: AudioDubbed}, web, CodeAudioNotDubbed, nil},
		{Criteria{Audio: AudioSubtitled}, web, CodeAudioNotSubtitled, nil},
		{Criteria{Types: []string{"Remux"}}, rel("Movie.2024.1080p", gib), CodeTypeUnknown, nil},
		{Criteria{Types: []string{"Remux"}}, web, CodeTypeNotAccepted, map[string]any{"type": "WEB-DL"}},
		{Criteria{MinSeeders: 3}, web, CodeTooFewSeeders, map[string]any{"seeders": 1, "min": 3}},
	} {
		ok, rej := Evaluate(tc.cr, tc.rel)
		if ok || rej.Code != tc.code || !maps.Equal(rej.Params, tc.params) {
			t.Errorf("%s: ok=%v code=%q params=%v, want %q %v", tc.code, ok, rej.Code, rej.Params, tc.code, tc.params)
		}
	}
}
