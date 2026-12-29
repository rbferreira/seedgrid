package wishlist

import (
	"reflect"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	cases := []struct {
		name    string
		c       Criteria
		wantErr string // "" = valid; otherwise the expected part of the message
	}{
		{"zero is valid", Criteria{}, ""},
		{"complete valid", Criteria{
			MinResolution: "720p", MaxResolution: "2160p",
			MinSizeBytes: 1 << 30, MaxSizeBytes: 50 << 30,
			Audio: AudioDubbed, Types: []string{"WEB-DL", "Remux"},
			MinSeeders: 1, TrackerIDs: []string{"t1"},
		}, ""},
		{"minimum resolution off the scale", Criteria{MinResolution: "4k"}, "invalid minimum resolution"},
		{"maximum resolution off the scale", Criteria{MaxResolution: "hd"}, "invalid maximum resolution"},
		{"minimum above maximum", Criteria{MinResolution: "1080p", MaxResolution: "720p"}, "above the maximum"},
		{"negative minimum size", Criteria{MinSizeBytes: -1}, "negative minimum size"},
		{"negative maximum size", Criteria{MaxSizeBytes: -1}, "negative maximum size"},
		{"minimum size above maximum", Criteria{MinSizeBytes: 10, MaxSizeBytes: 5}, "minimum size 10 is above the maximum 5"},
		{"minimum size without maximum is valid", Criteria{MinSizeBytes: 5}, ""},
		{"audio outside the values", Criteria{Audio: "multi"}, "invalid audio"},
		{"negative seeders", Criteria{MinSeeders: -1}, "negative minimum seeders"},
	}
	for _, tc := range cases {
		err := tc.c.Validate()
		if tc.wantErr == "" {
			if err != nil {
				t.Errorf("%s: Validate() = %v, want nil", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: Validate() = %v, want an error containing %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestValidateOneErrorPerProblem(t *testing.T) {
	err := Criteria{Audio: "x", MinSeeders: -1}.Validate()
	if err == nil {
		t.Fatal("Validate() = nil, want an error")
	}
	if got := len(strings.Split(err.Error(), "\n")); got != 2 {
		t.Errorf("Validate() returned %d problems, want 2: %v", got, err)
	}
}

func TestNormalize(t *testing.T) {
	in := Criteria{
		MinResolution: " 1080P ",
		Audio:         "",
		Types:         []string{" WEB-DL ", "web-dl", "", "Remux", "WEB-DL"},
		TrackerIDs:    []string{"t1", " t1 ", "", "t2", "t1"},
	}
	got := in.Normalize()
	want := Criteria{
		MinResolution: "1080p",
		Audio:         AudioAny,
		Types:         []string{"WEB-DL", "Remux"},
		TrackerIDs:    []string{"t1", "t2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Normalize() = %+v, want %+v", got, want)
	}
	// The receiver is not changed: the returned lists are new.
	if in.Audio != "" || len(in.Types) != 5 || len(in.TrackerIDs) != 5 {
		t.Errorf("Normalize changed the receiver: %+v", in)
	}
	if got := (Criteria{Audio: " DUBBED "}).Normalize().Audio; got != AudioDubbed {
		t.Errorf("Normalize().Audio = %q, want %q", got, AudioDubbed)
	}
}

// A type outside the list would never match any release; the spelling of a known type is
// normalized to the canonical one, however it arrives.
func TestCriteria_Types(t *testing.T) {
	got := Criteria{Types: []string{"web dl", "REMUX", "full-disc", "WEB-DL"}}.Normalize()
	want := []string{"WEB-DL", "Remux", "Full Disc"}
	if len(got.Types) != len(want) {
		t.Fatalf("Types = %v, want %v", got.Types, want)
	}
	for i := range want {
		if got.Types[i] != want[i] {
			t.Errorf("Types[%d] = %q, want %q", i, got.Types[i], want[i])
		}
	}
	if err := got.Validate(); err != nil {
		t.Errorf("known types: Validate = %v, want nil", err)
	}
	err := Criteria{Types: []string{"WEB-DL", "DVDRip"}}.Validate()
	if err == nil || !strings.Contains(err.Error(), "DVDRip") {
		t.Errorf("unknown type: Validate = %v, want an error naming DVDRip", err)
	}
}
