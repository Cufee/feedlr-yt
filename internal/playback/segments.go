package playback

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// headBytes covers every box or element that precedes the segment index:
// ftyp and moov in MP4, and SeekHead, Info and Tracks in WebM.
const headBytes = 16 << 10

// locateSegments reads the start of each stream to find its initialization
// and index byte ranges, which yt-dlp does not report. Representations that
// cannot be read are dropped; an empty audio or video side fails in collect.
func (s *Service) locateSegments(ctx context.Context, m *mpd) error {
	// googlevideo refuses a URL before its available_at time.
	var ready time.Time
	for _, a := range m.Periods[0].Sets {
		for _, rep := range a.Representations {
			if rep.availableAt.After(ready) {
				ready = rep.availableAt
			}
		}
	}
	if wait := ready.Sub(s.now()); wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	var wg sync.WaitGroup
	limit := make(chan struct{}, 8)
	for a := range m.Periods[0].Sets {
		for r := range m.Periods[0].Sets[a].Representations {
			rep := &m.Periods[0].Sets[a].Representations[r]
			wg.Add(1)
			go func() {
				defer wg.Done()
				limit <- struct{}{}
				defer func() { <-limit }()
				rep.Segment, _ = s.segmentRanges(ctx, rep.BaseURL, rep.agent)
			}()
		}
	}
	wg.Wait()
	sets := m.Periods[0].Sets[:0]
	for _, a := range m.Periods[0].Sets {
		reps := a.Representations[:0]
		for _, rep := range a.Representations {
			if rep.Segment != nil {
				reps = append(reps, rep)
			}
		}
		if a.Representations = reps; len(reps) > 0 {
			sets = append(sets, a)
		}
	}
	m.Periods[0].Sets = sets
	return ctx.Err()
}

func (s *Service) segmentRanges(ctx context.Context, target, agent string) (*segmentBase, error) {
	r, err := s.request(ctx, http.MethodGet, target, agent, fmt.Sprintf("bytes=0-%d", headBytes-1))
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusPartialContent && r.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("media status %d", r.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, headBytes))
	if err != nil {
		return nil, err
	}
	var init, first, last int64
	if len(data) >= 8 && string(data[4:8]) == "ftyp" {
		init, first, last, err = mp4Index(data)
	} else {
		init, first, last, err = webmIndex(data)
	}
	if err != nil {
		return nil, err
	}
	return &segmentBase{IndexRange: fmt.Sprintf("%d-%d", first, last), Initialization: initialization{Range: fmt.Sprintf("0-%d", init)}}, nil
}

// mp4Index returns the last byte of moov and the span of the sidx box.
func mp4Index(data []byte) (initEnd, first, last int64, err error) {
	var moovEnd int64 = -1
	for offset := int64(0); offset+8 <= int64(len(data)); {
		size := int64(binary.BigEndian.Uint32(data[offset:]))
		kind := string(data[offset+4 : offset+8])
		if size == 1 && offset+16 <= int64(len(data)) {
			size = int64(binary.BigEndian.Uint64(data[offset+8:]))
		}
		if size < 8 {
			break
		}
		switch kind {
		case "moov":
			moovEnd = offset + size - 1
		case "sidx":
			if moovEnd < 0 {
				return 0, 0, 0, errors.New("sidx before moov")
			}
			return moovEnd, offset, offset + size - 1, nil
		case "moof", "mdat":
			return 0, 0, 0, errors.New("no sidx")
		}
		offset += size
	}
	return 0, 0, 0, errors.New("sidx not found")
}

// webmIndex returns the byte before Cues and the span of the Cues element.
func webmIndex(data []byte) (initEnd, first, last int64, err error) {
	id, size, n, ok := ebmlElement(data)
	if !ok || id != 0x1a45dfa3 {
		return 0, 0, 0, errors.New("not WebM")
	}
	offset := int64(n) + size
	if id, _, n, ok = ebmlElement(data[min(offset, int64(len(data))):]); !ok || id != 0x18538067 {
		return 0, 0, 0, errors.New("no Segment")
	}
	for offset += int64(n); offset < int64(len(data)); {
		id, size, n, ok := ebmlElement(data[offset:])
		if !ok || size < 0 {
			break
		}
		switch id {
		case 0x1c53bb6b: // Cues
			return offset - 1, offset, offset + int64(n) + size - 1, nil
		case 0x1f43b675: // Cluster
			return 0, 0, 0, errors.New("Cues after Clusters")
		}
		offset += int64(n) + size
	}
	return 0, 0, 0, errors.New("Cues not found")
}

// ebmlElement decodes an element ID and data size. A size of -1 is unknown.
func ebmlElement(data []byte) (id uint32, size int64, n int, ok bool) {
	vint := func(b []byte, keepMarker bool) (uint64, int, bool) {
		if len(b) == 0 || b[0] == 0 {
			return 0, 0, false
		}
		width := 1
		for mask := byte(0x80); b[0]&mask == 0; mask >>= 1 {
			width++
		}
		if width > 8 || len(b) < width {
			return 0, 0, false
		}
		v := uint64(b[0])
		if !keepMarker {
			v &= uint64(0xff >> width)
		}
		allOnes := v == uint64(0xff>>width)
		for _, c := range b[1:width] {
			v = v<<8 | uint64(c)
			allOnes = allOnes && c == 0xff
		}
		if !keepMarker && allOnes {
			return ^uint64(0), width, true
		}
		return v, width, true
	}
	rawID, idWidth, ok := vint(data, true)
	if !ok || idWidth > 4 {
		return 0, 0, 0, false
	}
	rawSize, sizeWidth, ok := vint(data[idWidth:], false)
	if !ok {
		return 0, 0, 0, false
	}
	size = int64(rawSize)
	if rawSize == ^uint64(0) {
		size = -1
	}
	return uint32(rawID), size, idWidth + sizeWidth, true
}
