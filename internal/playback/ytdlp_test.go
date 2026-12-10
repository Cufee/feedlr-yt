package playback

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"
)

func TestBuildManifestFromYTDLPFormats(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	audio := func(id, language string, preference int, note, codec string) ytdlpFormat {
		return ytdlpFormat{ID: id, URL: mediaFixtureURL(exp, "audio/mp4", id), Protocol: "https", Container: "m4a_dash", VCodec: "none", ACodec: codec, TBR: 128, ASR: 44100, AudioChannels: 2, Language: language, LanguagePreference: preference, Note: note}
	}
	video := func(id, codec string, height int, tbr float64, dynamicRange string) ytdlpFormat {
		return ytdlpFormat{ID: id, URL: mediaFixtureURL(exp, "video/mp4", id), Protocol: "https", Container: "mp4_dash", VCodec: codec, ACodec: "none", Width: height * 16 / 9, Height: height, FPS: 29.97, TBR: tbr, DynamicRange: dynamicRange}
	}
	m, err := buildManifest([]ytdlpFormat{
		// yt-dlp lists a dub before the original and numbers format IDs by track.
		audio("140-13", "ja", -1, "Japanese, medium", "mp4a.40.2"),
		audio("140-drc", "en-US", 10, "English (US) original (default), medium, DRC", "mp4a.40.2"),
		audio("140-23", "en-US", 10, "English (US) original (default), medium", "mp4a.40.2"),
		audio("139-23", "en-US", 10, "English (US) original (default), low", "mp4a.40.5"),
		audio("140-24", "en-desc", -10, "English descriptive, medium", "mp4a.40.2"),
		// Profiles of one codec share a set, highest bitrate last.
		video("137", "avc1.640028", 1080, 4000, "SDR"),
		video("136", "avc1.4D401F", 720, 2000, "SDR"),
		video("337", "vp09.02.51.10.01.09.16.09.00", 2160, 20000, "HDR10"),
	})
	if err != nil {
		t.Fatal(err)
	}
	m.Periods[0] = m.Periods[0].withoutStableVolumeDuplicates()
	type set struct {
		lang, label string
		roles       []string
		ids         []string
	}
	var got []set
	for _, a := range m.Periods[0].Sets {
		s := set{lang: a.Lang, label: a.Label}
		for _, r := range a.Roles {
			s.roles = append(s.roles, r.Value)
		}
		for _, r := range a.Representations {
			s.ids = append(s.ids, r.ID)
		}
		got = append(got, s)
	}
	want := []set{
		{"ja", "Japanese", []string{"alternate", "dub"}, []string{"140-ja"}},
		{"en-US", "English (US) original", []string{"main"}, []string{"140-en-US", "139-en-US"}},
		{"en", "English descriptive", []string{"alternate", "description"}, []string{"140-en-desc"}},
		{"", "", nil, []string{"136", "137"}},
	}
	if len(got) != len(want) {
		t.Fatalf("sets = %+v", got)
	}
	for i := range want {
		if got[i].lang != want[i].lang || got[i].label != want[i].label || !slices.Equal(got[i].roles, want[i].roles) || !slices.Equal(got[i].ids, want[i].ids) {
			t.Fatalf("set %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if m.Duration != "PT60.000S" {
		t.Fatalf("duration %s", m.Duration)
	}
}

func TestSegmentIndexLocation(t *testing.T) {
	init, first, last, err := mp4Index(mp4Head())
	if err != nil || init != 99 || first != 100 || last != 200 {
		t.Fatalf("mp4: %d %d-%d %v", init, first, last, err)
	}
	element := func(id uint32, body []byte) []byte {
		b := binary.BigEndian.AppendUint32(nil, id)
		for b[0] == 0 {
			b = b[1:]
		}
		return append(append(b, 0x40, byte(len(body))), body...) // two-byte size
	}
	header := element(0x1a45dfa3, make([]byte, 20))
	info := append(element(0x114d9b74, make([]byte, 30)), element(0x1549a966, make([]byte, 40))...)
	cues := element(0x1c53bb6b, make([]byte, 50))
	cluster := element(0x1f43b675, make([]byte, 10))
	// Segment with an unknown size, as in live-encoded WebM.
	segment := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	data := slices.Concat(header, segment, info, cues, cluster)
	cuesStart := int64(len(header) + len(segment) + len(info))
	init, first, last, err = webmIndex(data)
	if err != nil || init != cuesStart-1 || first != cuesStart || last != cuesStart+int64(len(cues))-1 {
		t.Fatalf("webm: %d %d-%d %v", init, first, last, err)
	}
	if _, _, _, err := webmIndex(slices.Concat(header, segment, info, cluster, cues)); err == nil {
		t.Fatal("accepted Cues after the first Cluster, which SegmentBase cannot index")
	}
}
