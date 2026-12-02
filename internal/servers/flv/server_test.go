package flv

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/gortsplib/v5/pkg/description"

	"github.com/bluenviron/mediamtx/internal/auth"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/externalcmd"
	"github.com/bluenviron/mediamtx/internal/stream"
	"github.com/bluenviron/mediamtx/internal/test"
)

type dummyPath struct{}

func (p *dummyPath) Name() string {
	return "teststream"
}

func (p *dummyPath) SafeConf() *conf.Path {
	return &conf.Path{}
}

func (p *dummyPath) ExternalCmdEnv() externalcmd.Environment {
	return externalcmd.Environment{}
}

func (p *dummyPath) RemovePublisher(_ defs.PathRemovePublisherReq) {
}

func (p *dummyPath) RemoveReader(_ defs.PathRemoveReaderReq) {
}

func TestServerAPI(t *testing.T) {
	strm := &stream.Stream{
		OrigDesc:          &description.Session{Medias: []*description.Media{test.MediaH264}},
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1462,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	var reader defs.Reader

	pathManager := &test.PathManager{
		FindPathConfImpl: func(req defs.PathFindPathConfReq) (*defs.PathFindPathConfRes, error) {
			return &defs.PathFindPathConfRes{
				Conf:    &conf.Path{},
				AuthRes: &auth.Result{User: req.AccessRequest.Credentials.User},
			}, nil
		},
		AddReaderImpl: func(req defs.PathAddReaderReq) (*defs.PathAddReaderRes, error) {
			reader = req.Author
			return &defs.PathAddReaderRes{
				Path:   &dummyPath{},
				Stream: strm,
			}, nil
		},
	}

	s := &Server{
		WriteTimeout: conf.Duration(10 * time.Second),
		PathManager:  pathManager,
		Parent:       test.NilLogger,
	}
	err = s.Initialize()
	require.NoError(t, err)
	defer s.Close()

	// requests are routed by the WebRTC HTTP server
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(func(ctx *gin.Context) {
		s.Handle(ctx, strings.TrimSuffix(ctx.Request.URL.Path[1:], ".flv"))
	})
	hs := httptest.NewServer(router)
	defer hs.Close()

	var _ defs.APIFLVServer = s

	list, err := s.APIFLVConnsList()
	require.NoError(t, err)
	require.Empty(t, list.Items)

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr}

	before := time.Now()

	req, err := http.NewRequest(http.MethodGet, "http://myuser:mypass@"+strings.TrimPrefix(hs.URL, "http://")+"/teststream.flv?param=value", nil)
	require.NoError(t, err)
	req.Header.Set("User-Agent", "testagent")

	res, err := hc.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)

	// the FLV header (13 bytes) is counted once written
	require.Eventually(t, func() bool {
		list, err = s.APIFLVConnsList()
		return err == nil && len(list.Items) == 1 && list.Items[0].OutboundBytes >= 13
	}, 5*time.Second, 20*time.Millisecond)

	item := list.Items[0]
	require.NotEqual(t, uuid.Nil, item.ID)
	require.False(t, item.Created.Before(before))
	require.False(t, item.Created.After(time.Now()))
	require.NotEmpty(t, item.RemoteAddr)
	require.Equal(t, "teststream", item.Path)
	require.Equal(t, "teststream", item.SourcePath)
	require.Equal(t, "param=value", item.Query)
	require.Equal(t, "myuser", item.User)
	require.Equal(t, "testagent", item.UserAgent)

	require.Equal(t, &defs.APIPathReader{
		Type: defs.APIPathReaderTypeFLVConn,
		ID:   item.ID.String(),
	}, reader.APIReaderDescribe())

	got, err := s.APIFLVConnsGet(item.ID)
	require.NoError(t, err)
	require.Equal(t, item.ID, got.ID)

	_, err = s.APIFLVConnsGet(uuid.New())
	require.ErrorIs(t, err, ErrConnNotFound)
	require.ErrorIs(t, s.APIFLVConnsKick(uuid.New()), ErrConnNotFound)

	// a kicked connection is closed by the server and leaves the list
	require.NoError(t, s.APIFLVConnsKick(item.ID))

	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(body), 13)
	require.Equal(t, []byte("FLV"), body[:3])

	require.Eventually(t, func() bool {
		list, err = s.APIFLVConnsList()
		return err == nil && len(list.Items) == 0
	}, 5*time.Second, 20*time.Millisecond)
}
