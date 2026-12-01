package webrtc

// ABR read sessions.
//
// A path with 'abrVariants' is a virtual path: a WHEP reader of it is served
// from one of the variant paths, picked by codec (from the SDP offer) and by
// bitrate (switched at runtime). Every variant path is a normal path, so
// sourceOnDemand applies to it: a variant is pulled only while some session
// is reading it.
//
// One video track and one audio track are negotiated per session. Switching
// keeps the same SSRC and rewrites sequence numbers and timestamps so the
// browser sees one continuous stream. The switch happens at a keyframe of
// the target variant; until then the previous variant keeps playing, so
// there is no black screen even though the RTSP / RTMP / SRT source cannot
// be asked for a keyframe.
//
// Variants reach the edge with different delays and unrelated timestamps, so
// switching at whatever keyframe arrives first would skip or repeat picture.
// When the variants carry the same audio (same encoded frames, as a
// transcoder ladder does), the audio gives the timestamp difference between
// two variants (abrAligner). The target is then buffered from its keyframe
// and the switch is made when the active variant has played up to that
// keyframe: nothing is skipped and nothing is shown twice. A target that
// trails the active variant cannot be entered that way; when the keyframes
// of the two variants line up, the active variant is held at its next
// keyframe until the target delivers the same one (a short pause instead of
// repeated picture). See pendVideo and emitVideo.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtpav1"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph265"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/av1"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/opus"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	pwebrtc "github.com/pion/webrtc/v4"

	"github.com/bluenviron/mediamtx/internal/auth"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/protocols/webrtc"
	"github.com/bluenviron/mediamtx/internal/stream"
	"github.com/bluenviron/mediamtx/internal/unit"
)

const (
	abrPayloadMaxSize = 1188

	// automatic controller
	abrDownLoss         = 0.10 // fraction lost in a receiver report
	abrDownLossSevere   = 0.25
	abrUpLoss           = 0.02
	abrSwitchCooldown   = 4 * time.Second
	abrUpStableInitial  = 10 * time.Second
	abrUpStableMax      = 120 * time.Second
	abrFailedUpWindow   = 10 * time.Second
	abrAudioPTSTolerant = 500 * time.Millisecond

	// content alignment of a switch
	abrAlignWait    = 600 * time.Millisecond // for the timestamp difference, once the target delivers
	abrAlignSettle  = 500 * time.Millisecond // a pull starts with a burst of old frames
	abrAlignSlack   = 300 * time.Millisecond // sources deliver in batches
	abrHoldMax      = time.Second            // pause while a trailing target reaches the switch point
	abrAlignTimeout = 6 * time.Second        // then switch without alignment
	abrPendMax      = 6 * time.Second        // target frames kept while waiting
	abrDrainRate    = 2                      // buffered items sent per item received after a switch
	abrDrainMax     = 1500                   // items
	abrAlignHistory = 600                    // audio frames remembered per variant (~12 s)
	abrAlignVotes   = 5
)

// abrDebug enables test-only PATCH fields (simCapKbps).
var abrDebug = os.Getenv("MTX_ABR_DEBUG") == "1"

func abrRandUint32() uint32 {
	var b [4]byte
	rand.Read(b[:]) //nolint:errcheck
	return binary.BigEndian.Uint32(b[:])
}

func abrTicksToDur(v int64, clockRate int64) time.Duration {
	return time.Duration(v/clockRate)*time.Second + time.Duration(v%clockRate)*time.Second/time.Duration(clockRate)
}

func abrDurToTicks(d time.Duration, clockRate int64) int64 {
	return int64(d/time.Second)*clockRate + int64(d%time.Second)*clockRate/int64(time.Second)
}

// offerCodecs returns the video codecs ("av1", "h265", "h264") present in the offer, in offer order.
func offerCodecs(offer []byte) []string {
	var desc sdp.SessionDescription
	if err := desc.Unmarshal(offer); err != nil {
		return nil
	}

	var out []string
	for _, media := range desc.MediaDescriptions {
		if media.MediaName.Media != "video" {
			continue
		}
		for _, attr := range media.Attributes {
			if attr.Key != "rtpmap" {
				continue
			}
			parts := strings.SplitN(attr.Value, " ", 2)
			if len(parts) != 2 {
				continue
			}
			var c string
			switch strings.ToUpper(strings.Split(parts[1], "/")[0]) {
			case "AV1":
				c = "av1"
			case "H264":
				c = "h264"
			case "H265":
				c = "h265"
			default:
				continue
			}
			if !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	return out
}

// abrPickCodec chooses the codec of the session.
// Order: ?codec= query, then server preference (H265, AV1, H264), limited to what
// both the offer and the configured variants support.
func abrPickCodec(offer []byte, query string, variants []conf.ABRVariant) (string, error) {
	inOffer := offerCodecs(offer)

	var configured []string
	for _, v := range variants {
		if !slices.Contains(configured, v.Codec) {
			configured = append(configured, v.Codec)
		}
	}

	// Browsers only offer H265 where they can decode it (hardware), so an
	// offer with H265 can take it.
	prefs := []string{"h265", "av1", "h264"}
	if q, err := url.ParseQuery(query); err == nil && q.Get("codec") != "" {
		prefs = []string{strings.ToLower(q.Get("codec"))}
	}

	for _, c := range prefs {
		if slices.Contains(inOffer, c) && slices.Contains(configured, c) {
			return c, nil
		}
	}

	return "", fmt.Errorf("no common codec: offer has %v, path has %v, wanted %v", inOffer, configured, prefs)
}

// abrPayloadHash hashes the encoded audio of a unit.
func abrPayloadHash(p unit.Payload) (uint64, bool) {
	var parts [][]byte
	switch pl := p.(type) {
	case unit.PayloadMPEG4Audio:
		parts = pl
	case unit.PayloadOpus:
		parts = pl
	case unit.PayloadAC3:
		parts = pl
	case unit.PayloadMPEG1Audio:
		parts = pl
	case unit.PayloadMPEG4AudioLATM:
		parts = [][]byte{pl}
	case unit.PayloadG711:
		parts = [][]byte{pl}
	case unit.PayloadLPCM:
		parts = [][]byte{pl}
	case unit.PayloadFLAC:
		parts = [][]byte{pl}
	default:
		return 0, false
	}

	h := fnv.New64a()
	n := 0
	for _, part := range parts {
		h.Write(part) //nolint:errcheck
		n += len(part)
	}
	if n == 0 {
		return 0, false
	}
	return h.Sum64(), true
}

// abrAlignMap is the recent audio of one variant: hash of a frame -> its PTS.
type abrAlignMap struct {
	entries map[uint64]time.Duration
	// hashes seen more than once (silence): they cannot place a frame in time
	dup  map[uint64]struct{}
	ring []uint64
}

func (m *abrAlignMap) add(h uint64, pts time.Duration) {
	if _, ok := m.dup[h]; ok {
		return
	}
	if _, ok := m.entries[h]; ok {
		delete(m.entries, h)
		if len(m.dup) >= abrAlignHistory {
			clear(m.dup)
		}
		m.dup[h] = struct{}{}
		return
	}
	if len(m.ring) >= abrAlignHistory {
		delete(m.entries, m.ring[0])
		m.ring = m.ring[1:]
	}
	m.entries[h] = pts
	m.ring = append(m.ring, h)
}

// abrAligner finds the timestamp difference between the active and the
// target variant from audio frames that both carry.
type abrAligner struct {
	maps  map[int]*abrAlignMap
	votes map[time.Duration]int
	total int

	// c = target PTS - active PTS of the same content, valid when ready
	ready bool
	c     time.Duration
}

// retarget forgets everything but the audio of the active variant.
func (al *abrAligner) retarget(active int) {
	for idx := range al.maps {
		if idx != active {
			delete(al.maps, idx)
		}
	}
	al.votes = nil
	al.total = 0
	al.ready = false
	al.c = 0
}

func (al *abrAligner) hasAudio() bool {
	for _, m := range al.maps {
		if len(m.entries) != 0 || len(m.dup) != 0 {
			return true
		}
	}
	return false
}

func (al *abrAligner) add(idx int, active int, target int, h uint64, pts time.Duration) {
	if idx != active && idx != target {
		return
	}

	if al.maps == nil {
		al.maps = make(map[int]*abrAlignMap)
	}
	m := al.maps[idx]
	if m == nil {
		m = &abrAlignMap{entries: make(map[uint64]time.Duration), dup: make(map[uint64]struct{})}
		al.maps[idx] = m
	}
	m.add(h, pts)

	if al.ready || active < 0 || target < 0 {
		return
	}

	other := active
	if idx == active {
		other = target
	}
	o := al.maps[other]
	if o == nil {
		return
	}
	if _, ok := m.dup[h]; ok {
		return
	}
	opts, ok := o.entries[h]
	if !ok {
		return
	}

	diff := pts - opts
	if idx == active {
		diff = -diff
	}
	diff = diff.Round(time.Millisecond)

	if al.votes == nil {
		al.votes = make(map[time.Duration]int)
	}
	al.votes[diff]++
	al.total++

	if n := al.votes[diff]; n >= abrAlignVotes && n*10 >= al.total*8 {
		al.ready = true
		al.c = diff
	}
}

// abrItem is a unit of the target variant that waits for the switch, or of
// the active variant that waits behind the ones buffered before the switch.
type abrItem struct {
	audio bool
	u     *unit.Unit
	pts   time.Duration
	key   bool
}

type abrSeen struct {
	wall time.Time
	pts  time.Duration
}

type abrState struct {
	Codec       string            `json:"codec"`
	Mode        string            `json:"mode"`
	Active      *conf.ABRVariant  `json:"active"`
	Pending     *conf.ABRVariant  `json:"pending"`
	Variants    []conf.ABRVariant `json:"variants"`
	Loss        float64           `json:"loss"`
	PLIs        uint64            `json:"plis"`
	NACKs       uint64            `json:"nacks"`
	Switches    int               `json:"switches"`
	LastSwitch  string            `json:"lastSwitch"`
	SwitchDelay int64             `json:"switchDelayMs"`
	// whether the last switch continued the picture exactly, and the picture
	// time it skipped (+) or repeated (-) otherwise, when known
	SwitchAligned bool   `json:"switchAligned"`
	SwitchJump    *int64 `json:"switchJumpMs,omitempty"`
	UpStableFor   int64  `json:"upStableForMs"`
	SimCapKbps    int    `json:"simCapKbps,omitempty"`
	SimDropped    uint64 `json:"simDropped,omitempty"`
}

type abrPatch struct {
	Mode       string `json:"mode"`  // "auto" | "manual"
	Layer      string `json:"layer"` // variant path
	Name       string `json:"name"`  // or variant name
	Step       string `json:"step"`  // "up" | "down"
	SimCapKbps *int   `json:"simCapKbps"`
}

// abrVariantReader is the reader of one variant path.
// It is a separate defs.Reader so that the path can close it without closing the session.
type abrVariantReader struct {
	a      *abrSession
	idx    int
	path   defs.Path
	strm   *stream.Stream
	r      *stream.Reader
	closed chan struct{}
	once   sync.Once
}

// Log implements logger.Writer.
func (vr *abrVariantReader) Log(level logger.Level, format string, args ...any) {
	vr.a.s.Log(level, "[abr %s] "+format, append([]any{vr.a.variants[vr.idx].Path}, args...)...)
}

// Close implements defs.Reader.
func (vr *abrVariantReader) Close() {
	vr.once.Do(func() { close(vr.closed) })
}

// APIReaderDescribe implements defs.Reader.
func (vr *abrVariantReader) APIReaderDescribe() *defs.APIPathReader {
	return vr.a.s.APIReaderDescribe()
}

type abrSession struct {
	s        *session
	ctx      context.Context
	codec    string
	variants []conf.ABRVariant // of codec, highest bitrate first

	videoTrack *webrtc.OutboundTrack
	audioTrack *webrtc.OutboundTrack
	h264Enc    *rtph264.Encoder
	h265Enc    *rtph265.Encoder
	av1Enc     *rtpav1.Encoder

	chFatal chan error

	mutex   sync.Mutex
	readers map[int]*abrVariantReader
	active  int
	target  int
	mode    string

	// timeline (same for audio and video): out = variant PTS + offset[variant]
	offset        time.Duration
	ntpBase       time.Time
	videoTSBase   uint32
	audioTSBase   uint32
	lastVideoOut  time.Duration
	lastVideoPTS  time.Duration // of the active variant, before offset
	lastFrameDur  time.Duration
	videoStarted  bool
	audioSeq      uint16
	audioNextTS   uint32
	audioStarted  bool
	switchReqTime time.Time

	// content alignment of the pending switch
	align      abrAligner
	pend       []abrItem // target variant, from a keyframe
	pendFirst  time.Time // arrival of the first target frame
	pendNewest time.Duration
	pendSeen   []abrSeen // arrivals of the last second, to tell a burst from live delivery
	urgent     bool      // the switch answers packet loss: do not wait for a clean point
	drain      []abrItem // active variant, not sent yet

	// hold: the active variant waits at a keyframe for a target that trails
	activeKeys []time.Duration // PTS of its last keyframes
	holdOK     bool            // keyframes of the two variants line up
	holdFailed bool
	holding    bool
	holdStart  time.Time
	holdPTS    time.Duration
	held       []abrItem

	now        func() time.Time
	writeVideo func(pkt *rtp.Packet, ntp time.Time)
	writeAudio func(pkt *rtp.Packet, ntp time.Time)

	switchAligned bool
	switchJump    *time.Duration

	// stats / controller
	loss         float64
	highLossRuns int
	plis         uint64
	nacks        uint64
	switches     int
	lastSwitch   time.Time
	switchDelay  time.Duration
	lastUp       time.Time
	upStable     time.Duration
	goodSince    time.Time

	// link emulation (MTX_ABR_DEBUG=1)
	simCapKbps int
	simTokens  float64
	simLast    time.Time
	simDropped uint64
}

func (a *abrSession) initialize() {
	a.readers = make(map[int]*abrVariantReader)
	a.active = -1
	a.target = -1
	a.mode = "auto"
	a.upStable = abrUpStableInitial
	a.videoTSBase = abrRandUint32()
	a.audioTSBase = abrRandUint32()
	a.audioSeq = uint16(abrRandUint32())
	a.chFatal = make(chan error, 1)
	a.now = time.Now
	a.writeVideo = func(pkt *rtp.Packet, ntp time.Time) {
		a.videoTrack.WriteRTPWithNTP(pkt, ntp) //nolint:errcheck
	}
	a.writeAudio = func(pkt *rtp.Packet, ntp time.Time) {
		a.audioTrack.WriteRTPWithNTP(pkt, ntp) //nolint:errcheck
	}
}

func (a *abrSession) logf(level logger.Level, format string, args ...any) {
	if a.s != nil {
		a.s.Log(level, format, args...)
	}
}

// clearPending drops what was buffered for a switch. Must be called with mutex held.
func (a *abrSession) clearPending() {
	a.pend = nil
	a.pendSeen = nil
	a.pendFirst = time.Time{}
	a.holdOK = false
	a.holdFailed = false
	a.align.retarget(a.active)
	a.releaseHold()
}

func (a *abrSession) fatal(err error) {
	select {
	case a.chFatal <- err:
	default:
	}
}

func (a *abrSession) findFormats(desc *description.Session) (*description.Media, format.Format, *description.Media, *format.Opus) {
	var vMedia *description.Media
	var vFormat format.Format

	switch a.codec {
	case "av1":
		var f *format.AV1
		vMedia = desc.FindFormat(&f)
		if f != nil {
			vFormat = f
		}
	case "h265":
		var f *format.H265
		vMedia = desc.FindFormat(&f)
		if f != nil {
			vFormat = f
		}
	case "h264":
		var f *format.H264
		vMedia = desc.FindFormat(&f)
		if f != nil {
			vFormat = f
		}
	}

	var opusFormat *format.Opus
	aMedia := desc.FindFormat(&opusFormat)

	return vMedia, vFormat, aMedia, opusFormat
}

// openVariant adds a reader to a variant path. It blocks until the
// path source is ready (on-demand pull) or fails.
func (a *abrSession) openVariant(idx int) (*abrVariantReader, error) {
	ip, _, _ := net.SplitHostPort(a.s.remoteAddr)

	vr := &abrVariantReader{
		a:      a,
		idx:    idx,
		closed: make(chan struct{}),
	}

	res, err := a.s.pathManager.AddReader(defs.PathAddReaderReq{
		Author: vr,
		AccessRequest: defs.PathAccessRequest{
			Name:      a.variants[idx].Path,
			Query:     a.s.query,
			UserAgent: a.s.userAgent,
			Proto:     auth.ProtocolWebRTC,
			ID:        &a.s.uuid,
			IP:        net.ParseIP(ip),
			SkipAuth:  true, // authenticated on the ABR path
		},
	})
	if err != nil {
		return nil, err
	}

	vr.path = res.Path
	vr.strm = res.Stream

	vMedia, vFormat, aMedia, opusFormat := a.findFormats(res.Stream.OrigDesc)
	if vFormat == nil {
		res.Path.RemoveReader(defs.PathRemoveReaderReq{Author: vr})
		return nil, fmt.Errorf("variant '%s' has no %s track", a.variants[idx].Path, a.codec)
	}

	vr.r = &stream.Reader{Parent: vr}

	vr.r.OnData(vMedia, vFormat, func(u *unit.Unit) error {
		if u.NilPayload() {
			return nil
		}
		a.onVideo(idx, u)
		return nil
	})

	if opusFormat != nil {
		vr.r.OnData(aMedia, opusFormat, func(u *unit.Unit) error {
			a.onAudio(idx, u)
			return nil
		})
	} else {
		// audio that is not forwarded still tells where a variant is in time
		for _, m := range res.Stream.OrigDesc.Medias {
			if m.Type != description.MediaTypeAudio || len(m.Formats) == 0 {
				continue
			}
			rate := int64(m.Formats[0].ClockRate())
			if rate <= 0 {
				continue
			}
			vr.r.OnData(m, m.Formats[0], func(u *unit.Unit) error {
				if u.NilPayload() {
					return nil
				}
				a.mutex.Lock()
				a.alignAudio(idx, u, rate)
				a.mutex.Unlock()
				return nil
			})
			break
		}
	}

	return vr, nil
}

func (a *abrSession) startVariant(vr *abrVariantReader) {
	vr.strm.AddReader(vr.r)
	vr.Log(logger.Info, "reading")

	go func() {
		var err error
		select {
		case err = <-vr.r.Error():
		case <-vr.closed:
			err = fmt.Errorf("closed")
		case <-a.ctx.Done():
			err = fmt.Errorf("terminated")
		}

		vr.strm.RemoveReader(vr.r)
		vr.path.RemoveReader(defs.PathRemoveReaderReq{Author: vr})

		a.mutex.Lock()
		cur := a.readers[vr.idx] == vr
		if cur {
			delete(a.readers, vr.idx)
		}
		wasActive := cur && a.active == vr.idx
		if cur && a.target == vr.idx {
			a.target = -1
			a.clearPending()
		}
		a.mutex.Unlock()

		vr.Log(logger.Info, "stopped: %v", err)

		if wasActive && a.ctx.Err() == nil {
			a.fatal(fmt.Errorf("active variant '%s' closed: %w", a.variants[vr.idx].Path, err))
		}
	}()
}

// requestSwitch must be called with mutex held.
func (a *abrSession) requestSwitch(idx int, why string, urgent bool) {
	if idx < 0 || idx >= len(a.variants) || idx == a.target {
		return
	}

	// cancel a pending switch to another variant
	if a.target >= 0 {
		if vr, ok := a.readers[a.target]; ok && a.target != a.active {
			vr.Close()
		}
		a.target = -1
		a.clearPending()
	}

	if idx == a.active {
		return
	}

	a.logf(logger.Info, "[abr] switch requested -> %s (%s)", a.variants[idx].Path, why)
	a.target = idx
	a.switchReqTime = a.now()
	a.urgent = urgent
	a.clearPending()

	if _, ok := a.readers[idx]; ok {
		return
	}

	go func() {
		vr, err := a.openVariant(idx)

		a.mutex.Lock()
		defer a.mutex.Unlock()

		if err != nil {
			a.s.Log(logger.Warn, "[abr] cannot open '%s': %v", a.variants[idx].Path, err)
			if a.target == idx {
				a.target = -1
				a.clearPending()
			}
			return
		}

		if a.target != idx || a.ctx.Err() != nil {
			// superseded while opening
			vr.path.RemoveReader(defs.PathRemoveReaderReq{Author: vr})
			return
		}

		a.readers[idx] = vr
		a.startVariant(vr)
	}()
}

// onVideo is called by the reader goroutine of a variant.
func (a *abrSession) onVideo(idx int, u *unit.Unit) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	var randomAccess bool
	switch pl := u.Payload.(type) {
	case unit.PayloadAV1:
		randomAccess = av1.IsRandomAccess2(pl)
	case unit.PayloadH265:
		randomAccess = h265.IsRandomAccess(pl)
	case unit.PayloadH264:
		randomAccess = h264.IsRandomAccess(pl)
	}

	pts := abrTicksToDur(u.PTS, 90000)

	switch {
	case idx == a.target && a.active < 0:
		// first variant of the session: start at its first keyframe
		if !randomAccess {
			return
		}
		a.offset = -pts
		a.ntpBase = a.now()
		a.finishSwitch("first keyframe")
		a.sendVideo(u, pts, randomAccess)

	case idx == a.target:
		a.pendVideo(u, pts, randomAccess)

	case idx == a.active:
		a.fromActive(abrItem{u: u, pts: pts, key: randomAccess})
	}
}

// fromActive takes a unit of the active variant. Must be called with mutex held.
func (a *abrSession) fromActive(it abrItem) {
	if len(a.drain) != 0 {
		a.drain = append(a.drain, it)
		a.drainStep(abrDrainRate)
	} else {
		a.emit(it)
	}
}

// emit sends a unit of the active variant, unless a switch or a hold takes
// it. Must be called with mutex held.
func (a *abrSession) emit(it abrItem) {
	if it.audio {
		if a.holding {
			a.held = append(a.held, it)
		} else {
			a.sendAudio(it.u)
		}
		return
	}
	a.emitVideo(it)
}

// alignTol is how far two frames of different variants can be apart and
// still show the same picture. Must be called with mutex held.
func (a *abrSession) alignTol() time.Duration {
	return min(max(a.lastFrameDur/2, 5*time.Millisecond), 50*time.Millisecond)
}

// behind reports whether the active variant has already played the picture
// of a target frame. Needs align.ready. Must be called with mutex held.
func (a *abrSession) behind(targetPTS time.Duration) bool {
	return targetPTS <= a.lastVideoPTS+a.align.c+a.alignTol()
}

// settled reports whether the target is past the burst of old frames a pull
// starts with: only then does its position say whether it trails the active
// variant. Must be called with mutex held.
func (a *abrSession) settled(now time.Time) bool {
	for len(a.pendSeen) != 0 && now.Sub(a.pendSeen[0].wall) > 2*abrAlignSettle {
		a.pendSeen = a.pendSeen[1:]
	}
	if len(a.pendSeen) == 0 {
		return false
	}
	first := a.pendSeen[0]
	age := now.Sub(first.wall)
	if age < abrAlignSettle {
		return false
	}
	// live delivery advances as fast as the clock
	return a.pendNewest-first.pts <= age*3/2+abrAlignSlack
}

// keyframesLineUp reports whether the active variant had a keyframe with the
// picture of this target keyframe. Must be called with mutex held.
func (a *abrSession) keyframesLineUp(targetPTS time.Duration) bool {
	tol := a.alignTol()
	for _, k := range a.activeKeys {
		if d := k + a.align.c - targetPTS; d >= -tol && d <= tol {
			return true
		}
	}
	return false
}

// pendVideo buffers a frame of the target variant and decides whether to
// switch without a clean point. Must be called with mutex held.
//
// The buffer starts at a keyframe (its head). With the timestamp difference
// known, the head is either
//   - ahead: the active variant has not played that picture yet. The switch
//     is made by emitVideo when the active variant reaches it: exact.
//   - behind: the active variant is past it. Entering there repeats picture,
//     so a later keyframe replaces the head. A target that trails the active
//     variant is always behind: emitVideo then holds the active variant at
//     its next keyframe until the target delivers that keyframe. Where that
//     cannot work (keyframes do not line up, or there is no time for it),
//     the switch is made at a keyframe as it arrives, which repeats only the
//     delay between the two variants.
func (a *abrSession) pendVideo(u *unit.Unit, pts time.Duration, key bool) {
	now := a.now()
	if a.pendFirst.IsZero() {
		a.pendFirst = now
	}

	newHead := false
	switch {
	case key && (len(a.pend) == 0 || !a.align.ready || a.behind(a.pend[0].pts)):
		a.pend = nil
		newHead = true
	case len(a.pend) == 0:
		return // wait for a keyframe
	}

	a.pend = append(a.pend, abrItem{u: u, pts: pts, key: key})
	a.pendNewest = pts
	a.pendSeen = append(a.pendSeen, abrSeen{wall: now, pts: pts})

	if pts-a.pend[0].pts > abrPendMax {
		for i := len(a.pend) - 1; i > 0; i-- {
			if a.pend[i].key && !a.pend[i].audio {
				a.pend = slices.Clone(a.pend[i:])
				break
			}
		}
	}

	since := now.Sub(a.pendFirst)
	head := a.pend[0].pts

	if !a.align.ready {
		wait := abrAlignWait
		if !a.align.hasAudio() {
			wait = 0
		}
		if since >= wait {
			a.completeSwitch(false, "no common audio")
		}
		return
	}

	if a.holding {
		switch want := a.holdPTS + a.align.c; {
		case newHead && head >= want-a.alignTol() && head <= want+a.alignTol():
			a.completeSwitch(true, "")
		case newHead && head > want || now.Sub(a.holdStart) >= abrHoldMax:
			// not the keyframe that was waited for
			a.holdFailed = true
			a.holdOK = false
			a.releaseHold()
		}
		return
	}

	if !a.behind(head) {
		if since >= abrAlignTimeout {
			a.completeSwitch(false, "active variant stalled")
		}
		return
	}

	if !a.settled(now) {
		return
	}

	// the target trails
	switch {
	case a.urgent:
		// right away, unless that repeats much more than the delay between the two
		if newHead || a.lastVideoPTS+a.align.c-head <= time.Second {
			a.completeSwitch(false, "target trails, urgent")
		}
	case since >= abrAlignTimeout:
		a.completeSwitch(false, "timeout")
	case newHead && !a.holdFailed && a.keyframesLineUp(head):
		a.holdOK = true // emitVideo holds at the next keyframe
	case newHead:
		a.completeSwitch(false, "target trails")
	}
}

// completeSwitch makes the target variant the active one, starting with the
// head of its buffer. Must be called with mutex held.
func (a *abrSession) completeSwitch(exact bool, why string) {
	head := a.pend[0]

	var jump *time.Duration
	if a.align.ready {
		j := head.pts - (a.lastVideoPTS + a.align.c) - a.lastFrameDur
		jump = &j
	}

	if exact {
		// same content keeps the same output time
		if off := a.offset - a.align.c; head.pts+off > a.lastVideoOut {
			a.offset = off
		} else {
			exact = false
		}
	}
	if !exact {
		a.offset = a.lastVideoOut + a.lastFrameDur - head.pts
		a.audioStarted = false // re-anchor audio on the new variant
	}

	queue := a.pend
	a.pend = nil
	a.switchAligned = exact
	a.switchJump = jump

	desc := "aligned"
	if exact && a.holding {
		desc = fmt.Sprintf("aligned, paused %d ms", a.now().Sub(a.holdStart).Milliseconds())
	}
	if !exact {
		desc = "not aligned: " + why
		if jump != nil {
			desc += fmt.Sprintf(", picture jumps %+d ms", jump.Milliseconds())
		}
	}
	if abrDebug {
		desc += fmt.Sprintf(" [c=%v votes=%d/%d head=%v last=%v newest=%v since=%v]",
			a.align.c, a.align.votes[a.align.c], a.align.total, head.pts, a.lastVideoPTS,
			a.pendNewest, a.now().Sub(a.pendFirst))
	}
	a.finishSwitch(fmt.Sprintf("%s, %d buffered", desc, len(queue)))

	// frames of the previous variant that were not sent are dropped
	a.drain = queue
	a.drainStep(abrDrainRate)
}

// finishSwitch updates the state after a.offset was set for the target. Must be called with mutex held.
func (a *abrSession) finishSwitch(desc string) {
	prev := a.active
	a.active = a.target
	a.target = -1
	a.switches++
	a.lastSwitch = a.now()
	a.switchDelay = a.lastSwitch.Sub(a.switchReqTime)
	a.goodSince = a.lastSwitch
	a.highLossRuns = 0
	a.pendFirst = time.Time{}
	a.pendSeen = nil
	a.drain = nil
	a.activeKeys = nil
	a.holding = false
	a.held = nil
	a.holdOK = false
	a.holdFailed = false
	a.align.retarget(a.active)
	if prev < 0 {
		a.audioStarted = false
	}

	a.logf(logger.Info, "[abr] switched to %s at keyframe after %v (%s)",
		a.variants[a.active].Path, a.switchDelay, desc)

	if prev >= 0 {
		if vr, ok := a.readers[prev]; ok {
			go vr.Close()
		}
	}
}

// releaseHold sends what a hold kept back. Must be called with mutex held.
func (a *abrSession) releaseHold() {
	if !a.holding {
		return
	}
	a.holding = false
	held := a.held
	a.held = nil
	for _, it := range held {
		if it.audio {
			a.sendAudio(it.u)
		} else {
			a.sendVideo(it.u, it.pts, it.key)
		}
	}
}

// drainStep sends buffered items of the active variant. They are sent
// faster than they arrive, not all at once: a burst of a second of video
// would be lost on a real link. Must be called with mutex held.
func (a *abrSession) drainStep(n int) {
	if len(a.drain) > abrDrainMax {
		n = len(a.drain)
	}
	for i := 0; i < n && len(a.drain) != 0; i++ {
		it := a.drain[0]
		a.drain = a.drain[1:]
		if len(a.drain) == 0 {
			a.drain = nil
		}
		a.emit(it)
	}
}

// emitVideo sends a frame of the active variant, unless the target variant
// continues from this frame (switch) or will soon (hold). Must be called with mutex held.
func (a *abrSession) emitVideo(it abrItem) {
	if a.target >= 0 && a.align.ready && a.videoStarted {
		// the target has the keyframe for this picture: switch
		if len(a.pend) != 0 && !a.behind(a.pend[0].pts) && it.pts+a.align.c >= a.pend[0].pts-a.alignTol() {
			a.completeSwitch(true, "")
			return
		}

		if a.holding {
			a.held = append(a.held, it)
			if a.now().Sub(a.holdStart) >= abrHoldMax {
				a.holdFailed = true
				a.holdOK = false
				a.releaseHold()
			}
			return
		}

		// the target trails and its keyframes line up with these: it will
		// deliver this keyframe soon. Wait for it here.
		if it.key && a.holdOK && !a.holdFailed {
			a.holding = true
			a.holdStart = a.now()
			a.holdPTS = it.pts
			a.held = append(a.held, it)
			return
		}
	}

	a.sendVideo(it.u, it.pts, it.key)
}

// sendVideo writes a frame of the active variant. Must be called with mutex held.
func (a *abrSession) sendVideo(u *unit.Unit, pts time.Duration, key bool) {
	out := pts + a.offset
	if a.videoStarted {
		if d := out - a.lastVideoOut; d > 0 && d < time.Second {
			a.lastFrameDur = d
		}
	} else {
		a.lastFrameDur = 40 * time.Millisecond
	}
	a.lastVideoOut = out
	a.lastVideoPTS = pts
	a.videoStarted = true

	if key {
		if len(a.activeKeys) >= 4 {
			a.activeKeys = a.activeKeys[1:]
		}
		a.activeKeys = append(a.activeKeys, pts)
	}

	var packets []*rtp.Packet
	var err error
	switch pl := u.Payload.(type) {
	case unit.PayloadAV1:
		packets, err = a.av1Enc.Encode(pl)
	case unit.PayloadH265:
		packets, err = a.h265Enc.Encode(pl)
	case unit.PayloadH264:
		packets, err = a.h264Enc.Encode(pl)
	}
	if err != nil {
		return
	}

	ts := a.videoTSBase + uint32(abrDurToTicks(out, 90000))
	ntp := a.ntpBase.Add(out)

	for _, pkt := range packets {
		pkt.Timestamp = ts
		if !a.simAllow(len(pkt.Payload) + 12) {
			continue
		}
		a.writeVideo(pkt, ntp)
	}
}

// alignAudio records an audio frame for the aligner. Must be called with mutex held.
func (a *abrSession) alignAudio(idx int, u *unit.Unit, clockRate int64) {
	if h, ok := abrPayloadHash(u.Payload); ok {
		a.align.add(idx, a.active, a.target, h, abrTicksToDur(u.PTS, clockRate))
	}
}

func (a *abrSession) onAudio(idx int, u *unit.Unit) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	a.alignAudio(idx, u, 48000)

	if a.audioTrack == nil {
		return
	}

	switch {
	case idx == a.target && a.active >= 0:
		// goes out with the video it belongs to
		if len(a.pend) != 0 {
			a.pend = append(a.pend, abrItem{audio: true, u: u})
		}

	case idx == a.active && a.videoStarted:
		a.fromActive(abrItem{audio: true, u: u})
	}
}

// sendAudio writes audio of the active variant. Must be called with mutex held.
func (a *abrSession) sendAudio(u *unit.Unit) {
	out := abrTicksToDur(u.PTS, 48000) + a.offset
	if out < 0 {
		return
	}
	ts := a.audioTSBase + uint32(abrDurToTicks(out, 48000))

	// keep timestamps contiguous (Chrome wants precise ones), re-anchor on drift or switch
	tol := uint32(abrDurToTicks(abrAudioPTSTolerant, 48000))
	if d := int32(ts - a.audioNextTS); !a.audioStarted || d > int32(tol) || d < -int32(tol) {
		a.audioNextTS = ts
		a.audioStarted = true
	}

	for _, orig := range u.RTPPackets {
		pkt := &rtp.Packet{
			Header:  orig.Header,
			Payload: orig.Payload,
		}
		pkt.SequenceNumber = a.audioSeq
		a.audioSeq++
		pkt.Timestamp = a.audioNextTS
		a.audioNextTS += uint32(opus.PacketDuration2(pkt.Payload))

		if !a.simAllow(len(pkt.Payload) + 12) {
			continue
		}
		a.writeAudio(pkt, a.ntpBase.Add(out))
	}
}

// simAllow is a token bucket emulating a capped link. Must be called with mutex held.
func (a *abrSession) simAllow(n int) bool {
	if a.simCapKbps <= 0 {
		return true
	}
	now := time.Now()
	rate := float64(a.simCapKbps) * 1000 / 8 // bytes/s
	burst := rate * 0.1
	a.simTokens += now.Sub(a.simLast).Seconds() * rate
	a.simLast = now
	if a.simTokens > burst {
		a.simTokens = burst
	}
	if a.simTokens < float64(n) {
		a.simDropped++
		return false
	}
	a.simTokens -= float64(n)
	return true
}

// onVideoRTCP runs the automatic controller on receiver reports.
func (a *abrSession) onVideoRTCP(pkts []rtcp.Packet) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	for _, pkt := range pkts {
		switch p := pkt.(type) {
		case *rtcp.PictureLossIndication:
			a.plis++

		case *rtcp.TransportLayerNack:
			a.nacks++

		case *rtcp.ReceiverReport:
			for _, rep := range p.Reports {
				if rep.SSRC != 0 {
					a.onLossReport(float64(rep.FractionLost) / 256)
				}
			}
		}
	}
}

func (a *abrSession) onLossReport(loss float64) {
	a.loss = loss
	now := time.Now()

	if loss >= abrDownLoss {
		a.highLossRuns++
		a.goodSince = time.Time{}
	} else {
		a.highLossRuns = 0
		if loss < abrUpLoss && a.goodSince.IsZero() {
			a.goodSince = now
		} else if loss >= abrUpLoss {
			a.goodSince = time.Time{}
		}
	}

	if a.mode != "auto" || a.active < 0 || a.target >= 0 || now.Sub(a.lastSwitch) < abrSwitchCooldown {
		return
	}

	// down: two lossy reports in a row, or one very lossy one
	if a.active < len(a.variants)-1 && (a.highLossRuns >= 2 || loss >= abrDownLossSevere) {
		if !a.lastUp.IsZero() && now.Sub(a.lastUp) < abrFailedUpWindow {
			// the last up-switch did not hold: wait longer before the next try
			a.upStable = min(a.upStable*2, abrUpStableMax)
		}
		a.lastUp = time.Time{}
		a.requestSwitch(a.active+1, fmt.Sprintf("loss %.0f%%", loss*100), true)
		return
	}

	// up: no loss for upStable. GCC is not used here: there is no send-side
	// estimate in MediaMTX, and an estimate cannot see headroom above the current rate anyway.
	if a.active > 0 && !a.goodSince.IsZero() && now.Sub(a.goodSince) >= a.upStable {
		if a.lastUp.IsZero() || now.Sub(a.lastUp) >= abrFailedUpWindow {
			// previous up held: reset backoff
			if !a.lastUp.IsZero() {
				a.upStable = abrUpStableInitial
			}
		}
		a.lastUp = now
		a.requestSwitch(a.active-1, fmt.Sprintf("no loss for %v", a.upStable), false)
	}
}

func (a *abrSession) state() *abrState {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return a.stateLocked()
}

func (a *abrSession) stateLocked() *abrState {
	st := &abrState{
		Codec:         a.codec,
		Mode:          a.mode,
		Variants:      a.variants,
		Loss:          a.loss,
		PLIs:          a.plis,
		NACKs:         a.nacks,
		Switches:      a.switches,
		SwitchDelay:   a.switchDelay.Milliseconds(),
		SwitchAligned: a.switchAligned,
		UpStableFor:   a.upStable.Milliseconds(),
		SimCapKbps:    a.simCapKbps,
		SimDropped:    a.simDropped,
	}
	if a.active >= 0 {
		v := a.variants[a.active]
		st.Active = &v
	}
	if a.target >= 0 {
		v := a.variants[a.target]
		st.Pending = &v
	}
	if a.switchJump != nil {
		ms := a.switchJump.Milliseconds()
		st.SwitchJump = &ms
	}
	if !a.lastSwitch.IsZero() {
		st.LastSwitch = a.lastSwitch.Format(time.RFC3339Nano)
	}
	return st
}

func (a *abrSession) patch(body []byte) (*abrState, error) {
	var p abrPatch
	if len(body) != 0 {
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, err
		}
	}

	a.mutex.Lock()
	defer a.mutex.Unlock()

	switch p.Mode {
	case "":
	case "auto", "manual":
		a.mode = p.Mode
		a.goodSince = time.Time{}
	default:
		return nil, fmt.Errorf("invalid mode '%s'", p.Mode)
	}

	if p.SimCapKbps != nil {
		if !abrDebug {
			return nil, fmt.Errorf("simCapKbps requires MTX_ABR_DEBUG=1")
		}
		a.simCapKbps = *p.SimCapKbps
		a.simLast = time.Now()
		a.simTokens = 0
	}

	target := -1
	switch {
	case p.Layer != "":
		for i, v := range a.variants {
			if v.Path == p.Layer {
				target = i
			}
		}
		if target < 0 {
			return nil, fmt.Errorf("unknown layer '%s'", p.Layer)
		}

	case p.Name != "":
		for i, v := range a.variants {
			if v.Name == p.Name {
				target = i
			}
		}
		if target < 0 {
			return nil, fmt.Errorf("no layer named '%s'", p.Name)
		}

	case p.Step == "down":
		target = min(max(a.active, 0)+1, len(a.variants)-1)

	case p.Step == "up":
		target = max(a.active-1, 0)

	case p.Step != "":
		return nil, fmt.Errorf("invalid step '%s'", p.Step)
	}

	if target >= 0 {
		// an explicit choice turns off the automatic controller
		if p.Mode == "" {
			a.mode = "manual"
		}
		a.requestSwitch(target, "PATCH", false)
	}

	return a.stateLocked(), nil
}

// abrResolvePath replaces $G1, $G2... in a variant path with the groups
// of the regular expression that matched the ABR path.
func abrResolvePath(p string, matches []string) string {
	return conf.ResolveABRVariantPath(p, matches)
}

// runReadABR serves a read session of a path that has abrVariants.
func (s *session) runReadABR(
	errGroupCtx context.Context,
	req *initialRequestReq,
	pathConf *conf.Path,
) (int, error) {
	codec, err := abrPickCodec(s.offer, s.query, pathConf.ABRVariants)
	if err != nil {
		return 406, err
	}

	a := &abrSession{
		s:     s,
		ctx:   errGroupCtx,
		codec: codec,
	}
	a.initialize()

	var matches []string
	if pathConf.Regexp != nil {
		matches = pathConf.Regexp.FindStringSubmatch(s.pathName)
	}

	for _, v := range pathConf.ABRVariants {
		if v.Codec == codec {
			v.Path = abrResolvePath(v.Path, matches)
			a.variants = append(a.variants, v)
		}
	}
	slices.SortStableFunc(a.variants, func(x, y conf.ABRVariant) int { return y.Bitrate - x.Bitrate })

	start := 0
	if q, err2 := url.ParseQuery(s.query); err2 == nil {
		switch h := q.Get("start"); h {
		case "", "high":
		case "low":
			start = len(a.variants) - 1
		default:
			for i, v := range a.variants {
				if v.Name == h || v.Path == h {
					start = i
				}
			}
		}
	}

	s.Log(logger.Info, "[abr] codec %s (offer has %v), %d variants, starting with %s",
		codec, offerCodecs(s.offer), len(a.variants), a.variants[start].Path)

	// cold start: the first variant is opened before the answer, as in a normal read
	vr, err := a.openVariant(start)
	if err != nil {
		if _, ok := errors.AsType[*defs.PathNoStreamAvailableError](err); ok {
			return 404, err
		}
		return 400, err
	}

	_, _, _, opusFormat := a.findFormats(vr.strm.OrigDesc)

	switch codec {
	case "av1":
		a.videoTrack = &webrtc.OutboundTrack{
			Caps: pwebrtc.RTPCodecCapability{MimeType: pwebrtc.MimeTypeAV1, ClockRate: 90000},
		}
		a.av1Enc = &rtpav1.Encoder{PayloadType: 105, PayloadMaxSize: abrPayloadMaxSize}
		err = a.av1Enc.Init()

	case "h265":
		a.videoTrack = &webrtc.OutboundTrack{
			Caps: pwebrtc.RTPCodecCapability{
				MimeType:    pwebrtc.MimeTypeH265,
				ClockRate:   90000,
				SDPFmtpLine: "level-id=93;profile-id=1;tier-flag=0;tx-mode=SRST",
			},
		}
		a.h265Enc = &rtph265.Encoder{PayloadType: 96, PayloadMaxSize: abrPayloadMaxSize}
		err = a.h265Enc.Init()

	case "h264":
		a.videoTrack = &webrtc.OutboundTrack{
			Caps: pwebrtc.RTPCodecCapability{
				MimeType:    pwebrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
			},
		}
		a.h264Enc = &rtph264.Encoder{PayloadType: 96, PayloadMaxSize: abrPayloadMaxSize, PacketizationMode: 1}
		err = a.h264Enc.Init()
	}
	if err != nil {
		vr.path.RemoveReader(defs.PathRemoveReaderReq{Author: vr})
		return 500, err
	}
	a.videoTrack.OnRTCP = a.onVideoRTCP

	if opusFormat != nil {
		a.audioTrack = &webrtc.OutboundTrack{
			Caps: pwebrtc.RTPCodecCapability{
				MimeType:    pwebrtc.MimeTypeOpus,
				ClockRate:   48000,
				Channels:    2,
				SDPFmtpLine: "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1",
			},
		}
	}

	iceServers, err := s.parent.generateICEServers(false)
	if err != nil {
		vr.path.RemoveReader(defs.PathRemoveReaderReq{Author: vr})
		return 500, err
	}

	pc := &webrtc.PeerConnection{
		Net:                          s.net,
		ICEUDPMux:                    s.iceUDPMux,
		ICETCPMux:                    s.iceTCPMux,
		SupportsIPv6:                 s.supportsIPv6,
		ICEServers:                   iceServers,
		IPsFromInterfaces:            s.ipsFromInterfaces,
		IPsFromInterfacesList:        s.ipsFromInterfacesList,
		IPsFromInterfacesExcludeList: s.ipsFromInterfacesExcludeList,
		AdditionalHosts:              s.additionalHosts,
		STUNGatherTimeout:            time.Duration(s.stunGatherTimeout),
		Publish:                      true,
		Log:                          s,
	}
	pc.OutboundTracks = append(pc.OutboundTracks, a.videoTrack)
	if a.audioTrack != nil {
		pc.OutboundTracks = append(pc.OutboundTracks, a.audioTrack)
	}

	err = pc.Start()
	if err != nil {
		vr.path.RemoveReader(defs.PathRemoveReaderReq{Author: vr})
		return 400, err
	}

	defer func() {
		s.mutex.Lock()
		pc.Close()
		s.mutex.Unlock()
	}()

	answer, err := pc.CreateFullAnswer(whipOffer(s.offer), false)
	if err != nil {
		vr.path.RemoveReader(defs.PathRemoveReaderReq{Author: vr})
		return 400, err
	}

	req.res <- initialRequestRes{
		answer: []byte(answer.SDP),
	}

	go s.readRemoteCandidates(s.offer, pc)

	err = pc.WaitUntilConnected(time.Duration(s.handshakeTimeout))
	if err != nil {
		vr.path.RemoveReader(defs.PathRemoveReaderReq{Author: vr})
		return 0, err
	}

	s.mutex.Lock()
	s.pc = pc
	s.abr = a
	s.mutex.Unlock()

	s.Log(logger.Info, "is reading from ABR path '%s' via '%s'", s.pathName, a.variants[start].Path)

	a.mutex.Lock()
	a.target = start
	a.switchReqTime = a.now()
	a.readers[start] = vr
	a.startVariant(vr)
	a.mutex.Unlock()

	select {
	case err = <-a.chFatal:
		return 0, err
	case <-pc.Failed():
		return 0, fmt.Errorf("peer connection closed")
	case <-errGroupCtx.Done():
		return 0, fmt.Errorf("terminated")
	}
}
