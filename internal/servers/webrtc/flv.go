package webrtc

// HTTP-FLV fallback, for clients without WebRTC: GET /<path>.flv
//
// A normal path is served as is. An ABR path is served from one of its
// variants (no layer switching): H264 by default, highest bitrate first;
// ?codec=av1|h265 selects that ladder (Enhanced FLV), ?start=low|<variant name>|<variant path>
// selects the layer. Opus audio is sent as Enhanced FLV too.
//
// Muxing reuses the RTMP muxer: RTMP message bodies of audio, video and
// script data are FLV tag bodies.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortmplib/pkg/amf0"
	"github.com/bluenviron/gortmplib/pkg/bytecounter"
	"github.com/bluenviron/gortmplib/pkg/message"
	"github.com/bluenviron/gortmplib/pkg/rawmessage"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/auth"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/protocols/httpp"
	"github.com/bluenviron/mediamtx/internal/protocols/rtmp"
	"github.com/bluenviron/mediamtx/internal/stream"
)

// flvConn implements gortmplib.Conn. Messages are marshaled into RTMP chunks
// and read back as raw messages, whose bodies are written as FLV tags.
type flvConn struct {
	w   http.ResponseWriter
	ctx context.Context

	buf      bytes.Buffer
	mw       *message.Writer
	rr       *rawmessage.Reader
	sent     atomic.Uint64
	tsOffset time.Duration
	tsSet    bool

	// tags written before the tracks are known wait here for the header
	started bool
	held    []byte
}

func (c *flvConn) initialize() error {
	c.mw = &message.Writer{BW: &c.buf, BCW: bytecounter.NewWriter(&c.buf)}
	c.mw.Initialize()
	c.rr = &rawmessage.Reader{BR: &c.buf, BCR: bytecounter.NewReader(&c.buf)}
	c.rr.Initialize()

	// larger chunks, less overhead in the internal round trip
	err := c.mw.Write(&message.SetChunkSize{Value: 65536})
	if err != nil {
		return err
	}
	_, err = c.rr.Read()
	if err != nil {
		return err
	}
	err = c.rr.SetChunkSize(65536)
	if err != nil {
		return err
	}

	return nil
}

// start writes the FLV header and what was written before it.
// The header must only announce tracks that are sent: a player waits for
// the first frame of each announced track before it shows anything.
func (c *flvConn) start(audio bool, video bool) error {
	var flags byte
	if audio {
		flags |= 0x04
	}
	if video {
		flags |= 0x01
	}

	c.started = true

	// header: version 1, tracks, header size 9, PreviousTagSize0
	err := c.writeRaw([]byte{'F', 'L', 'V', 1, flags, 0, 0, 0, 9, 0, 0, 0, 0})
	if err != nil {
		return err
	}

	held := c.held
	c.held = nil
	if len(held) == 0 {
		return nil
	}
	return c.writeRaw(held)
}

func (c *flvConn) writeRaw(b []byte) error {
	if !c.started {
		c.held = append(c.held, b...)
		return nil
	}

	n, err := c.w.Write(b)
	c.sent.Add(uint64(n))
	return err
}

// BytesReceived implements gortmplib.Conn.
func (c *flvConn) BytesReceived() uint64 {
	return 0
}

// BytesSent implements gortmplib.Conn.
func (c *flvConn) BytesSent() uint64 {
	return c.sent.Load()
}

// Read implements gortmplib.Conn. Nothing is received from a HTTP client.
func (c *flvConn) Read() (message.Message, error) {
	<-c.ctx.Done()
	return nil, fmt.Errorf("terminated")
}

// Write implements gortmplib.Conn.
func (c *flvConn) Write(msg message.Message) error {
	// FLV files carry onMetaData without the RTMP '@setDataFrame' wrapper
	if d, ok := msg.(*message.DataAMF0); ok && len(d.Payload) != 0 && d.Payload[0] == "@setDataFrame" {
		d2 := *d
		d2.Payload = d.Payload[1:]
		msg = &d2
	}

	err := c.mw.Write(msg)
	if err != nil {
		return err
	}
	raw, err := c.rr.Read()
	if err != nil {
		return err
	}

	switch message.Type(raw.Type) {
	case message.TypeAudio, message.TypeVideo, message.TypeDataAMF0:
	default:
		return nil
	}

	// start the timeline at zero for every client
	ts := raw.Timestamp
	if raw.Type != uint8(message.TypeDataAMF0) {
		if !c.tsSet {
			c.tsOffset = ts
			c.tsSet = true
		}
		ts = max(ts-c.tsOffset, 0)
	} else {
		ts = 0
	}
	ms := uint32(ts / time.Millisecond)

	tag := make([]byte, 11+len(raw.Body)+4)
	tag[0] = raw.Type
	tag[1] = byte(len(raw.Body) >> 16)
	tag[2] = byte(len(raw.Body) >> 8)
	tag[3] = byte(len(raw.Body))
	tag[4] = byte(ms >> 16)
	tag[5] = byte(ms >> 8)
	tag[6] = byte(ms)
	tag[7] = byte(ms >> 24)
	copy(tag[11:], raw.Body)
	binary.BigEndian.PutUint32(tag[11+len(raw.Body):], uint32(11+len(raw.Body)))

	err = c.writeRaw(tag)
	if err != nil {
		return err
	}

	if f, ok := c.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// flvNetConn satisfies the net.Conn that rtmp.FromStream uses for write deadlines.
// Deadlines are already applied by the HTTP server before every write.
type flvNetConn struct {
	net.Conn
}

func (flvNetConn) SetWriteDeadline(time.Time) error {
	return nil
}

// flvReader is the defs.Reader of a HTTP-FLV request.
type flvReader struct {
	s         *httpServer
	uuid      uuid.UUID
	created   time.Time
	remote    string
	path      string
	query     string
	userAgent string
	closed    chan struct{}

	// set before the reader is registered in the server
	sourcePath string
	user       string
	expiresAt  *time.Time
	conn       *flvConn
	reader     *stream.Reader
}

// Log implements logger.Writer.
func (r *flvReader) Log(level logger.Level, format string, args ...any) {
	r.s.Log(level, "[flv %s] "+format, append([]any{r.remote}, args...)...)
}

// Close implements defs.Reader.
func (r *flvReader) Close() {
	select {
	case <-r.closed:
	default:
		close(r.closed)
	}
}

// APIReaderDescribe implements defs.Reader.
func (r *flvReader) APIReaderDescribe() *defs.APIPathReader {
	return &defs.APIPathReader{
		Type: defs.APIPathReaderTypeFLVConn,
		ID:   r.uuid.String(),
	}
}

func (r *flvReader) apiItem() defs.APIFLVConn {
	return defs.APIFLVConn{
		ID:                      r.uuid,
		Created:                 r.created,
		RemoteAddr:              r.remote,
		Path:                    r.path,
		SourcePath:              r.sourcePath,
		Query:                   r.query,
		User:                    r.user,
		ExpiresAt:               r.expiresAt,
		UserAgent:               r.userAgent,
		OutboundBytes:           r.conn.BytesSent(),
		OutboundFramesDiscarded: r.reader.OutboundFramesDiscarded(),
	}
}

func (s *Server) addFLVConn(r *flvReader) {
	s.flvMutex.Lock()
	defer s.flvMutex.Unlock()
	if s.flvConns == nil {
		s.flvConns = make(map[uuid.UUID]*flvReader)
	}
	s.flvConns[r.uuid] = r
}

func (s *Server) removeFLVConn(r *flvReader) {
	s.flvMutex.Lock()
	defer s.flvMutex.Unlock()
	delete(s.flvConns, r.uuid)
}

// APIFLVConnsList implements defs.APIFLVServer.
func (s *Server) APIFLVConnsList() (*defs.APIFLVConnList, error) {
	s.flvMutex.RLock()
	defer s.flvMutex.RUnlock()

	data := &defs.APIFLVConnList{
		Items: make([]defs.APIFLVConn, 0, len(s.flvConns)),
	}
	for _, r := range s.flvConns {
		data.Items = append(data.Items, r.apiItem())
	}

	sort.Slice(data.Items, func(i, j int) bool {
		if !data.Items[i].Created.Equal(data.Items[j].Created) {
			return data.Items[i].Created.Before(data.Items[j].Created)
		}
		return data.Items[i].ID.String() < data.Items[j].ID.String()
	})

	return data, nil
}

// APIFLVConnsGet implements defs.APIFLVServer.
func (s *Server) APIFLVConnsGet(id uuid.UUID) (*defs.APIFLVConn, error) {
	s.flvMutex.RLock()
	defer s.flvMutex.RUnlock()

	r, ok := s.flvConns[id]
	if !ok {
		return nil, ErrFLVConnNotFound
	}

	item := r.apiItem()
	return &item, nil
}

// APIFLVConnsKick implements defs.APIFLVServer.
func (s *Server) APIFLVConnsKick(id uuid.UUID) error {
	s.flvMutex.RLock()
	defer s.flvMutex.RUnlock()

	r, ok := s.flvConns[id]
	if !ok {
		return ErrFLVConnNotFound
	}

	r.Close()
	return nil
}

// flvPickVariant picks the variant of an ABR path served by HTTP-FLV.
func flvPickVariant(pathConf *conf.Path, pathName string, query string) (string, string, error) {
	return conf.PickABRVariant(pathConf, pathName, query)
}

func (s *httpServer) onFLV(ctx *gin.Context, pathName string) {
	creds := &auth.Credentials{}
	creds.FromHTTP(ctx.Request)

	fr := &flvReader{
		s:         s,
		uuid:      uuid.New(),
		created:   time.Now(),
		remote:    httpp.RemoteAddr(ctx),
		path:      pathName,
		query:     ctx.Request.URL.RawQuery,
		userAgent: ctx.Request.Header.Get("User-Agent"),
		closed:    make(chan struct{}),
	}

	accessReq := defs.PathAccessRequest{
		Name:                 pathName,
		Query:                ctx.Request.URL.RawQuery,
		UserAgent:            ctx.Request.Header.Get("User-Agent"),
		Proto:                auth.ProtocolWebRTC,
		ID:                   &fr.uuid,
		Credentials:          creds,
		IP:                   net.ParseIP(ctx.ClientIP()),
		EnableAskCredentials: true,
	}

	confRes, err := s.pathManager.FindPathConf(defs.PathFindPathConfReq{
		Author:        fr,
		AccessRequest: accessReq,
	})
	if err != nil {
		s.writeFLVError(ctx, err)
		return
	}

	if confRes.AuthRes != nil {
		fr.user = confRes.AuthRes.User
		fr.expiresAt = confRes.AuthRes.ExpiresAt
	}

	// ABR paths are virtual: serve one of their variants
	var fourCcList amf0.StrictArray
	if len(confRes.Conf.ABRVariants) != 0 {
		var variant, codec string
		variant, codec, err = flvPickVariant(confRes.Conf, pathName, ctx.Request.URL.RawQuery)
		if err != nil {
			s.writeErrorNoLog(ctx, http.StatusNotAcceptable, err)
			return
		}
		switch codec {
		case "av1":
			fourCcList = amf0.StrictArray{"av01"}
		case "h265":
			fourCcList = amf0.StrictArray{"hvc1"}
		}
		accessReq.Name = variant
		accessReq.SkipAuth = true // authenticated on the ABR path
	}

	res, err := s.pathManager.AddReader(defs.PathAddReaderReq{
		Author:        fr,
		AccessRequest: accessReq,
	})
	if err != nil {
		s.writeFLVError(ctx, err)
		return
	}
	defer res.Path.RemoveReader(defs.PathRemoveReaderReq{Author: fr})

	reqCtx, cancel := context.WithCancel(ctx.Request.Context())
	defer cancel()

	ctx.Header("Content-Type", "video/x-flv")
	ctx.Header("Cache-Control", "no-cache")
	ctx.Writer.WriteHeader(http.StatusOK)

	c := &flvConn{w: ctx.Writer, ctx: reqCtx}
	err = c.initialize()
	if err != nil {
		return
	}

	// Opus has no place in legacy FLV: send it as Enhanced FLV, unless the
	// stream also has AAC, which every player reads
	var opusFormat *format.Opus
	var aacFormat *format.MPEG4Audio
	if res.Stream.OrigDesc.FindFormat(&opusFormat) != nil && res.Stream.OrigDesc.FindFormat(&aacFormat) == nil {
		fourCcList = append(fourCcList, "Opus")
	}

	r := &stream.Reader{Parent: fr}

	_, err = rtmp.FromStream(
		res.Stream.OrigDesc,
		res.Stream.OutDescCopy(),
		r,
		c,
		flvNetConn{},
		time.Duration(s.writeTimeout),
		fourCcList)
	if err != nil {
		fr.Log(logger.Warn, "%v", err)
		return
	}

	// some tracks cannot be carried and are skipped
	var hasAudio, hasVideo bool
	sent := r.Formats()
	for _, media := range res.Stream.OrigDesc.Medias {
		for _, forma := range media.Formats {
			if !slices.Contains(sent, forma) {
				continue
			}
			switch media.Type {
			case description.MediaTypeAudio:
				hasAudio = true
			case description.MediaTypeVideo:
				hasVideo = true
			}
		}
	}
	err = c.start(hasAudio, hasVideo)
	if err != nil {
		return
	}

	fr.Log(logger.Info, "is reading from path '%s' via HTTP-FLV, %s",
		res.Path.Name(), defs.FormatsInfo(r.Formats()))

	res.Stream.AddReader(r)
	defer res.Stream.RemoveReader(r)

	// listed once the reader is started, unlisted before it is stopped
	fr.sourcePath = res.Path.Name()
	fr.conn = c
	fr.reader = r
	s.parent.addFLVConn(fr)
	defer s.parent.removeFLVConn(fr)

	select {
	case err = <-r.Error():
		fr.Log(logger.Info, "closed: %v", err)
	case <-fr.closed:
		fr.Log(logger.Info, "closed: path closed the reader")
	case <-reqCtx.Done():
		fr.Log(logger.Info, "closed: client went away")
	}
}

func (s *httpServer) writeFLVError(ctx *gin.Context, err error) {
	if terr, ok := errors.AsType[*auth.Error](err); ok {
		if terr.AskCredentials {
			ctx.Header("WWW-Authenticate", `Basic realm="mediamtx"`)
		}
		s.writeErrorNoLog(ctx, http.StatusUnauthorized, fmt.Errorf("authentication error"))
		return
	}
	if _, ok := errors.AsType[*defs.PathNoStreamAvailableError](err); ok {
		s.writeErrorNoLog(ctx, http.StatusNotFound, err)
		return
	}
	s.writeErrorNoLog(ctx, http.StatusBadRequest, err)
}
