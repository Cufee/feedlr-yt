package playback

import (
	"slices"
	"testing"
	"time"
)

func TestBuildManifestFromPlayerFormats(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	type track = struct {
		DisplayName string `json:"displayName"`
		ID          string `json:"id"`
		IsDefault   bool   `json:"audioIsDefault"`
	}
	audio := func(itag int, codec string, t *track, drc bool) youtubeFormat {
		return youtubeFormat{Itag: itag, URL: mediaFixtureURL(exp, "audio/mp4", "a"), MimeType: `audio/mp4; codecs="` + codec + `"`, Bitrate: int64(itag) * 1000, AudioTrack: t, IsDRC: drc,
			InitRange: &range_{"0", "631"}, IndexRange: &range_{"632", "1351"}, ApproxDuration: "485000", SampleRate: "44100", Channels: 2}
	}
	video := func(itag int, codec string, height int, bitrate int64, transfer string) youtubeFormat {
		f := youtubeFormat{Itag: itag, URL: mediaFixtureURL(exp, "video/mp4", "v"), MimeType: `video/mp4; codecs="` + codec + `"`, Bitrate: bitrate, Width: height * 16 / 9, Height: height, FPS: 29.97,
			InitRange: &range_{"0", "740"}, IndexRange: &range_{"741", "1864"}, ApproxDuration: "484879"}
		f.ColorInfo = &struct {
			Transfer string `json:"transferCharacteristics"`
		}{transfer}
		return f
	}
	original := &track{"English (US) original", "en-US.4", true}
	m, err := buildManifest([]youtubeFormat{
		// YouTube lists a dub before the original.
		audio(140, "mp4a.40.2", &track{"Japanese", "ja.3", false}, false),
		audio(140, "mp4a.40.2", original, true),
		audio(140, "mp4a.40.2", original, false),
		audio(139, "mp4a.40.5", original, false),
		audio(140, "mp4a.40.2", &track{"English descriptive", "en.5", false}, false),
		// Profiles of one codec share a set, lowest bitrate first.
		video(137, "avc1.640028", 1080, 4000000, "COLOR_TRANSFER_CHARACTERISTICS_BT709"),
		video(136, "avc1.4d401f", 720, 2000000, ""),
		video(337, "vp09.02.51.10.01.09.16.09.00", 2160, 20000000, "COLOR_TRANSFER_CHARACTERISTICS_SMPTEST2084"),
	})
	if err != nil {
		t.Fatal(err)
	}
	m.Periods[0] = m.Periods[0].withoutStableVolumeDuplicates()
	type set struct {
		lang, label string
		roles, ids  []string
		ranges      string
	}
	var got []set
	for _, a := range m.Periods[0].Sets {
		s := set{lang: a.Lang, label: a.Label, ranges: a.Representations[0].Segment.Initialization.Range + "/" + a.Representations[0].Segment.IndexRange}
		for _, r := range a.Roles {
			s.roles = append(s.roles, r.Value)
		}
		for _, r := range a.Representations {
			s.ids = append(s.ids, r.ID)
		}
		got = append(got, s)
	}
	want := []set{
		{"ja", "Japanese", []string{"alternate", "dub"}, []string{"140-ja.3"}, "0-631/632-1351"},
		{"en-US", "English (US) original", []string{"main"}, []string{"139-en-US.4", "140-en-US.4"}, "0-631/632-1351"},
		{"en", "English descriptive", []string{"alternate", "description"}, []string{"140-en.5"}, "0-631/632-1351"},
		{"", "", nil, []string{"136", "137"}, "0-740/741-1864"},
	}
	if len(got) != len(want) {
		t.Fatalf("sets = %+v", got)
	}
	for i := range want {
		if got[i].lang != want[i].lang || got[i].label != want[i].label || !slices.Equal(got[i].roles, want[i].roles) || !slices.Equal(got[i].ids, want[i].ids) || got[i].ranges != want[i].ranges {
			t.Fatalf("set %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if m.Duration != "PT485.000S" {
		t.Fatalf("duration %s", m.Duration)
	}
}
