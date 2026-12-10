package playback

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ytdlpFormat is the subset of a yt-dlp format that a DASH representation needs.
type ytdlpFormat struct {
	ID                 string            `json:"format_id"`
	URL                string            `json:"url"`
	Protocol           string            `json:"protocol"`
	Container          string            `json:"container"`
	VCodec             string            `json:"vcodec"`
	ACodec             string            `json:"acodec"`
	Width              int               `json:"width"`
	Height             int               `json:"height"`
	FPS                float64           `json:"fps"`
	TBR                float64           `json:"tbr"`
	ASR                int               `json:"asr"`
	AudioChannels      int               `json:"audio_channels"`
	Size               int64             `json:"filesize"`
	Language           string            `json:"language"`
	LanguagePreference int               `json:"language_preference"`
	Note               string            `json:"format_note"`
	DynamicRange       string            `json:"dynamic_range"`
	DRM                any               `json:"has_drm"`
	AvailableAt        int64             `json:"available_at"`
	Headers            map[string]string `json:"http_headers"`
}

type ytdlpInfo struct {
	LiveStatus string        `json:"live_status"`
	Formats    []ytdlpFormat `json:"formats"`
}

// RunYTDLP runs the yt-dlp executable. It prints only the fields
// buildManifest reads, which keeps output small even with many captions.
func RunYTDLP(binary string) func(context.Context, string) ([]byte, error) {
	return func(ctx context.Context, id string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, "--ignore-config", "--no-warnings", "--no-playlist", "--no-progress",
			"-O", "%(.{live_status,formats})j", "--", "https://www.youtube.com/watch?v="+id)
		// yt-dlp starts Deno for YouTube's JS challenges; cancel both together.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = time.Second
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &limitedWriter{&stdout, 16 << 20}, &limitedWriter{&stderr, 64 << 10}
		if err := cmd.Run(); err != nil {
			// The last line is yt-dlp's ERROR, such as an unavailable video.
			lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
			return nil, fmt.Errorf("yt-dlp: %w: %s", err, lines[len(lines)-1])
		}
		return stdout.Bytes(), nil
	}
}

type limitedWriter struct {
	w     *bytes.Buffer
	limit int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.w.Len()+len(p) > l.limit {
		return 0, errors.New("yt-dlp output too large")
	}
	return l.w.Write(p)
}

// extract resolves a video with yt-dlp into a manifest whose representations
// all have byte ranges read from the media itself.
func (s *Service) extract(ctx context.Context, id string) (*resolved, error) {
	out, err := s.ytdlp(ctx, id)
	if err != nil {
		return nil, err
	}
	var info ytdlpInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, errors.Join(ErrInvalidManifest, err)
	}
	if info.LiveStatus != "" && info.LiveStatus != "not_live" && info.LiveStatus != "was_live" {
		return nil, errors.New("live or upcoming video")
	}
	m, err := buildManifest(info.Formats)
	if err != nil {
		return nil, errors.Join(ErrInvalidManifest, err)
	}
	m.Periods[0] = m.Periods[0].withoutStableVolumeDuplicates()
	if err := s.locateSegments(ctx, &m); err != nil {
		return nil, err
	}
	r, err := s.collect(m)
	if err != nil && !errors.Is(err, ErrExpired) {
		return nil, errors.Join(ErrInvalidManifest, err)
	}
	return r, err
}

const roleScheme = "urn:mpeg:dash:role:2011"

// buildManifest groups yt-dlp's single-file DASH formats into adaptation sets
// by container, codec family (so one set holds a whole AVC or VP9 ladder),
// audio recording and stable volume.
// Representation IDs follow itag[-language][-drc], the scheme that
// withoutStableVolumeDuplicates reads.
func buildManifest(formats []ytdlpFormat) (mpd, error) {
	type setKey struct {
		mime, codec, language string
		drc                   bool
	}
	var sets []adaptation
	var keys []setKey
	index := map[setKey]int{}
	labels := map[string]string{}
	preference := map[string]int{}
	ids := map[string]bool{}
	var duration float64
	for _, f := range formats {
		if f.Protocol != "https" || !strings.HasSuffix(f.Container, "_dash") || (f.DRM != nil && f.DRM != false) {
			continue
		}
		u, _, err := mediaURL(f.URL)
		if err != nil {
			continue
		}
		q := u.Query()
		mime := q.Get("mime")
		kind, _, _ := strings.Cut(mime, "/")
		codec := f.VCodec
		if kind == "audio" {
			codec = f.ACodec
		}
		if (kind != "audio" && kind != "video") || codec == "" || codec == "none" || f.TBR <= 0 {
			continue
		}
		if kind == "video" && f.DynamicRange != "" && f.DynamicRange != "SDR" {
			continue // HDR on an SDR display looks washed out.
		}
		itag, _, _ := strings.Cut(f.ID, "-")
		family, _, _ := strings.Cut(codec, ".")
		key := setKey{mime: mime, codec: family, drc: strings.HasSuffix(f.ID, "-drc")}
		rep := representation{ID: itag, Bandwidth: int64(f.TBR * 1000), Codecs: codec, BaseURL: f.URL, agent: f.Headers["User-Agent"]}
		if f.AvailableAt > 0 {
			rep.availableAt = time.Unix(f.AvailableAt, 0)
		}
		if kind == "video" {
			rep.Width, rep.Height = f.Width, f.Height
			if f.FPS > 0 {
				rep.FrameRate = strconv.Itoa(int(f.FPS + 0.5))
			}
		} else {
			if f.ASR > 0 {
				rep.Sampling = strconv.Itoa(f.ASR)
			}
			if f.AudioChannels > 0 {
				rep.Channels = &role{Scheme: "urn:mpeg:dash:23003:3:audio_channel_configuration:2011", Value: strconv.Itoa(f.AudioChannels)}
			}
			if f.Language != "" {
				key.language = f.Language
				rep.ID += "-" + f.Language
				preference[f.Language] = max(preference[f.Language], f.LanguagePreference)
				// format_note starts with YouTube's track name, when it has one.
				if name, _, _ := strings.Cut(f.Note, ", "); labels[f.Language] == "" && !slices.Contains([]string{"ultralow", "low", "medium", "high"}, name) {
					labels[f.Language] = strings.TrimSuffix(name, " (default)")
				}
			}
		}
		if key.drc {
			rep.ID += "-drc"
		}
		if ids[rep.ID] {
			continue // Two recordings in one language; keep the first.
		}
		ids[rep.ID] = true
		if d, err := strconv.ParseFloat(q.Get("dur"), 64); err == nil && d > duration {
			duration = d
		}
		i, ok := index[key]
		if !ok {
			i = len(sets)
			index[key] = i
			keys = append(keys, key)
			sets = append(sets, adaptation{ID: strconv.Itoa(i), MIME: mime, ContentType: kind})
		}
		sets[i].Representations = append(sets[i].Representations, rep)
	}
	if duration <= 0 {
		return mpd{}, errors.New("no DASH formats")
	}
	// yt-dlp ranks the original recording highest, then YouTube's default.
	original, best := "", -1
	for language, p := range preference {
		if p > best || (p == best && language < original) {
			original, best = language, p
		}
	}
	for i, key := range keys {
		// Single-recording manifests omit language roles, as the player expects.
		if len(preference) > 1 && key.language != "" {
			sets[i].Lang, sets[i].Label = strings.TrimSuffix(key.language, "-desc"), labels[key.language]
			switch {
			case strings.HasSuffix(key.language, "-desc"):
				sets[i].Roles = []role{{roleScheme, "alternate"}, {roleScheme, "description"}}
			case key.language == original:
				sets[i].Roles = []role{{roleScheme, "main"}}
			default:
				sets[i].Roles = []role{{roleScheme, "alternate"}, {roleScheme, "dub"}}
			}
		}
		if key.drc {
			sets[i].Roles = append(sets[i].Roles, role{roleScheme, "enhanced-audio-intelligibility"})
			if sets[i].Label != "" {
				sets[i].Label += " (Stable Volume)"
			}
		}
		slices.SortStableFunc(sets[i].Representations, func(a, b representation) int { return cmp.Compare(a.Bandwidth, b.Bandwidth) })
	}
	return mpd{
		XMLNS: "urn:mpeg:dash:schema:mpd:2011", Type: "static", Profiles: "urn:mpeg:dash:profile:isoff-on-demand:2011",
		Duration: "PT" + strconv.FormatFloat(duration, 'f', 3, 64) + "S", MinBuffer: "PT1.5S",
		Periods: []period{{Sets: sets}},
	}, nil
}

// mediaURL accepts only signed googlevideo.com URLs and returns their expiry.
func mediaURL(raw string) (*url.URL, time.Time, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Port() != "" || !googleVideoHost.MatchString(u.Hostname()) || u.Path != "/videoplayback" {
		return nil, time.Time{}, errors.New("media origin not allowed")
	}
	exp, err := strconv.ParseInt(u.Query().Get("expire"), 10, 64)
	if err != nil {
		return nil, time.Time{}, errors.New("missing URL expiry")
	}
	return u, time.Unix(exp, 0).Add(-5 * time.Second), nil
}
