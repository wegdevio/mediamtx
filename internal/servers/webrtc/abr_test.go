package webrtc

import (
	"encoding/binary"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/unit"
)

const abrTestOffer = "v=0\r\n" +
	"o=- 1 1 IN IP4 127.0.0.1\r\n" +
	"s=-\r\n" +
	"t=0 0\r\n" +
	"m=video 9 UDP/TLS/RTP/SAVPF 96 102 45\r\n" +
	"a=rtpmap:96 VP8/90000\r\n" +
	"a=rtpmap:102 H264/90000\r\n" +
	"a=rtpmap:45 AV1/90000\r\n" +
	"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n" +
	"a=rtpmap:111 opus/48000/2\r\n"

func TestABRPickCodec(t *testing.T) {
	both := []conf.ABRVariant{
		{Path: "a", Codec: "h264", Bitrate: 1},
		{Path: "b", Codec: "av1", Bitrate: 1},
	}

	require.Equal(t, []string{"h264", "av1"}, offerCodecs([]byte(abrTestOffer)))

	c, err := abrPickCodec([]byte(abrTestOffer), "", both)
	require.NoError(t, err)
	require.Equal(t, "av1", c) // server preference

	c, err = abrPickCodec([]byte(abrTestOffer), "codec=h264", both)
	require.NoError(t, err)
	require.Equal(t, "h264", c)

	c, err = abrPickCodec([]byte(abrTestOffer), "", both[:1])
	require.NoError(t, err)
	require.Equal(t, "h264", c)

	noAV1 := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 VP8/90000\r\n"
	_, err = abrPickCodec([]byte(noAV1), "", both)
	require.Error(t, err)

	withH265 := abrTestOffer[:strings.Index(abrTestOffer, "m=audio")] + "a=rtpmap:49 H265/90000\r\n" +
		abrTestOffer[strings.Index(abrTestOffer, "m=audio"):]
	require.Equal(t, []string{"h264", "av1", "h265"}, offerCodecs([]byte(withH265)))
	all := append(both, conf.ABRVariant{Path: "c", Codec: "h265", Bitrate: 1})

	c, err = abrPickCodec([]byte(withH265), "", all)
	require.NoError(t, err)
	require.Equal(t, "h265", c) // server preference

	c, err = abrPickCodec([]byte(abrTestOffer), "", all)
	require.NoError(t, err)
	require.Equal(t, "av1", c) // H265 not offered

	c, err = abrPickCodec([]byte(withH265), "", both)
	require.NoError(t, err)
	require.Equal(t, "av1", c) // no H265 variants
}

func TestABRResolvePath(t *testing.T) {
	m := regexp.MustCompile(`^abr/(.+)_(\d+)$`).FindStringSubmatch("abr/stream_12")
	require.Equal(t, "hbn/stream_h264_1080", abrResolvePath("hbn/$G1_h264_1080", m))
	require.Equal(t, "x/12/stream", abrResolvePath("x/$G2/$G1", m))
	require.Equal(t, "static", abrResolvePath("static", nil))
}

// abrSim feeds an abrSession with two variants that carry the same picture
// and audio with different timestamps and different delays.
type abrSim struct {
	a    *abrSession
	wall time.Time
	// picture numbers and RTP timestamps that were sent
	sent []int
	ts   []uint32
}

const (
	abrSimFrame = 40 * time.Millisecond
	abrSimGOP   = 50 // frames
)

func newABRSim(t *testing.T) *abrSim {
	sim := &abrSim{wall: time.Unix(1000, 0)}

	a := &abrSession{
		codec:    "h264",
		variants: []conf.ABRVariant{{Path: "high"}, {Path: "low"}},
	}
	a.initialize()
	a.now = func() time.Time { return sim.wall }
	a.h264Enc = &rtph264.Encoder{PayloadType: 96, PayloadMaxSize: abrPayloadMaxSize, PacketizationMode: 1}
	require.NoError(t, a.h264Enc.Init())
	a.writeVideo = func(pkt *rtp.Packet, _ time.Time) {
		sim.sent = append(sim.sent, int(binary.BigEndian.Uint32(pkt.Payload[1:])))
		sim.ts = append(sim.ts, pkt.Timestamp)
	}
	// readers exist already: requestSwitch does not open paths
	a.readers[0] = &abrVariantReader{a: a, idx: 0, closed: make(chan struct{})}
	a.readers[1] = &abrVariantReader{a: a, idx: 1, closed: make(chan struct{})}

	sim.a = a
	return sim
}

type abrSimVariant struct {
	idx      int
	tsOffset time.Duration // PTS = picture time + tsOffset
	delay    time.Duration // arrival = picture time + delay
	from     time.Duration // delivered from this wall time on
	burst    time.Duration // on start, also the frames of this much time before, at once
	audio    bool
}

// run plays the variants from wall time 0 to 'until'; 'at' runs when the wall time reaches it.
func (sim *abrSim) run(until time.Duration, variants []abrSimVariant, at time.Duration, fn func()) {
	start := sim.wall
	done := false

	for w := time.Duration(0); w < until; w += 10 * time.Millisecond {
		sim.wall = start.Add(w)
		if !done && w >= at {
			done = true
			sim.a.mutex.Lock()
			fn()
			sim.a.mutex.Unlock()
		}

		for _, v := range variants {
			if w < v.from {
				continue
			}
			// picture times that arrive in this step
			lo, hi := w-v.delay, w-v.delay+10*time.Millisecond
			if w == v.from {
				lo -= v.burst
				// a pull starts at a keyframe
				lo = lo / (abrSimGOP * abrSimFrame) * (abrSimGOP * abrSimFrame)
			}
			for c := max(lo, 0) / (20 * time.Millisecond) * (20 * time.Millisecond); c < hi; c += 20 * time.Millisecond {
				if c < lo {
					continue
				}
				if c%abrSimFrame == 0 {
					n := int(c / abrSimFrame)
					nalu := []byte{0x41, 0, 0, 0, 0}
					if n%abrSimGOP == 0 {
						nalu[0] = 0x65
					}
					binary.BigEndian.PutUint32(nalu[1:], uint32(n))
					sim.a.onVideo(v.idx, &unit.Unit{
						PTS:     abrDurToTicks(c+v.tsOffset, 90000),
						Payload: unit.PayloadH264{nalu},
					})
				}
				if v.audio {
					au := make([]byte, 8)
					binary.BigEndian.PutUint64(au, uint64(c)*2654435761)
					sim.a.mutex.Lock()
					sim.a.alignAudio(v.idx, &unit.Unit{
						PTS:     abrDurToTicks(c+v.tsOffset, 48000),
						Payload: unit.PayloadMPEG4Audio{au},
					}, 48000)
					sim.a.mutex.Unlock()
				}
			}
		}
	}
}

// jumps returns the picture steps that are not +1, and checks the RTP timestamps.
func (sim *abrSim) jumps(t *testing.T) []int {
	var out []int
	for i := 1; i < len(sim.sent); i++ {
		require.Greater(t, int32(sim.ts[i]-sim.ts[i-1]), int32(0), "RTP timestamp must increase")
		if d := sim.sent[i] - sim.sent[i-1]; d != 1 {
			out = append(out, d)
		}
	}
	return out
}

func TestABRSwitchAligned(t *testing.T) {
	for _, ca := range []struct {
		name      string
		highDelay time.Duration
		lowDelay  time.Duration
		toHigh    bool
		burst     time.Duration
		urgent    bool
		audio     bool
		aligned   bool
		// picture steps other than +1, in frames
		minJump, maxJump int
	}{
		// the target is ahead of the active variant: no picture lost or repeated
		{name: "up, warm", highDelay: 100 * time.Millisecond, lowDelay: 600 * time.Millisecond, toHigh: true, audio: true, aligned: true},
		{name: "up, cold burst", highDelay: 100 * time.Millisecond, lowDelay: 600 * time.Millisecond, toHigh: true, burst: 2 * time.Second, audio: true, aligned: true},
		{name: "down, low ahead", highDelay: 600 * time.Millisecond, lowDelay: 100 * time.Millisecond, audio: true, aligned: true},
		{name: "same delay", highDelay: 300 * time.Millisecond, lowDelay: 300 * time.Millisecond, toHigh: true, audio: true, aligned: true},
		// the target trails: the active variant pauses at a keyframe until the target has it
		{name: "down, low trails", highDelay: 100 * time.Millisecond, lowDelay: 600 * time.Millisecond, audio: true, aligned: true},
		{name: "down, low trails, cold burst", highDelay: 100 * time.Millisecond, lowDelay: 600 * time.Millisecond, burst: 2 * time.Second, audio: true, aligned: true},
		{name: "up, high trails", highDelay: 400 * time.Millisecond, lowDelay: 200 * time.Millisecond, toHigh: true, burst: 2 * time.Second, audio: true, aligned: true},
		// no time for that after packet loss: the delay between the two is repeated, not more
		{name: "down, low trails, urgent", highDelay: 100 * time.Millisecond, lowDelay: 600 * time.Millisecond, urgent: true, audio: true, minJump: -40, maxJump: -12},
		// the target trails by more than a pause should last
		{name: "down, low trails far", highDelay: 100 * time.Millisecond, lowDelay: 1600 * time.Millisecond, audio: true, minJump: -40, maxJump: -37},
		// no audio: first keyframe, as before
		{name: "no audio", highDelay: 100 * time.Millisecond, lowDelay: 600 * time.Millisecond, toHigh: true, minJump: -50, maxJump: 50},
	} {
		t.Run(ca.name, func(t *testing.T) {
			sim := newABRSim(t)

			const switchAt = 5300 * time.Millisecond
			high := abrSimVariant{idx: 0, tsOffset: 4000 * time.Second, delay: ca.highDelay, audio: ca.audio}
			low := abrSimVariant{idx: 1, tsOffset: 7 * time.Second, delay: ca.lowDelay, audio: ca.audio}

			from, to := &high, &low
			if ca.toHigh {
				from, to = &low, &high
			}
			to.from = switchAt
			to.burst = ca.burst

			sim.a.target = from.idx
			sim.run(12*time.Second, []abrSimVariant{high, low}, switchAt, func() {
				sim.a.requestSwitch(to.idx, "test", ca.urgent)
			})

			require.Equal(t, to.idx, sim.a.active)
			require.Equal(t, -1, sim.a.target)
			require.Equal(t, 2, sim.a.switches)
			require.Equal(t, ca.aligned, sim.a.switchAligned)
			require.Empty(t, sim.a.drain)
			require.False(t, sim.a.holding)
			require.Empty(t, sim.a.held)

			jumps := sim.jumps(t)
			if ca.aligned {
				require.Empty(t, jumps)
			} else {
				require.Len(t, jumps, 1)
				require.GreaterOrEqual(t, jumps[0], ca.minJump)
				require.LessOrEqual(t, jumps[0], ca.maxJump)
			}

			// caught up with the target: the last picture sent is the newest one received
			newest := int((12*time.Second - 10*time.Millisecond - to.delay) / abrSimFrame)
			require.Equal(t, newest, sim.sent[len(sim.sent)-1])
		})
	}
}

func TestABRAlignerIgnoresRepeatedAudio(t *testing.T) {
	var al abrAligner

	// silence: the same frame over and over, at a misleading distance
	for i := range 50 {
		al.add(0, 0, 1, 42, time.Duration(i)*20*time.Millisecond)
		al.add(1, 0, 1, 42, time.Duration(i)*20*time.Millisecond+time.Second)
	}
	require.False(t, al.ready)

	for i := range 10 {
		al.add(0, 0, 1, uint64(1000+i), time.Duration(i)*20*time.Millisecond)
		al.add(1, 0, 1, uint64(1000+i), time.Duration(i)*20*time.Millisecond+3*time.Second)
	}
	require.True(t, al.ready)
	require.Equal(t, 3*time.Second, al.c)
}
