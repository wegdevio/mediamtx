package api_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/api"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/servers/webrtc"
	"github.com/bluenviron/mediamtx/internal/test"
)

// testFLVServer is a WebRTC server that serves HTTP-FLV too.
type testFLVServer struct {
	conns  map[uuid.UUID]*defs.APIFLVConn
	kicked []uuid.UUID
}

func (*testFLVServer) APISessionsList() (*defs.APIWebRTCSessionList, error) {
	return &defs.APIWebRTCSessionList{}, nil
}

func (*testFLVServer) APISessionsGet(uuid.UUID) (*defs.APIWebRTCSession, error) {
	return nil, webrtc.ErrSessionNotFound
}

func (*testFLVServer) APISessionsKick(uuid.UUID) error {
	return webrtc.ErrSessionNotFound
}

func (s *testFLVServer) APIFLVConnsList() (*defs.APIFLVConnList, error) {
	items := make([]defs.APIFLVConn, 0, len(s.conns))
	for _, c := range s.conns {
		items = append(items, *c)
	}
	return &defs.APIFLVConnList{Items: items}, nil
}

func (s *testFLVServer) APIFLVConnsGet(id uuid.UUID) (*defs.APIFLVConn, error) {
	c, ok := s.conns[id]
	if !ok {
		return nil, webrtc.ErrFLVConnNotFound
	}
	return c, nil
}

func (s *testFLVServer) APIFLVConnsKick(id uuid.UUID) error {
	_, ok := s.conns[id]
	if !ok {
		return webrtc.ErrFLVConnNotFound
	}
	s.kicked = append(s.kicked, id)
	return nil
}

func TestFLVConns(t *testing.T) {
	id1 := uuid.New()
	id2 := uuid.New()
	created := time.Date(2026, time.December, 2, 8, 0, 0, 0, time.UTC)

	flvServer := &testFLVServer{
		conns: map[uuid.UUID]*defs.APIFLVConn{
			id1: {
				ID:            id1,
				Created:       created,
				RemoteAddr:    "192.168.1.1:5000",
				Path:          "app/table",
				SourcePath:    "pull/app/table_hdx",
				Query:         "start=low",
				UserAgent:     "agent",
				OutboundBytes: 2000,
			},
			id2: {
				ID:         id2,
				Created:    created.Add(time.Minute),
				Path:       "mypath",
				SourcePath: "mypath",
			},
		},
	}

	a := api.API{
		Address:      "localhost:9997",
		ReadTimeout:  conf.Duration(10 * time.Second),
		WriteTimeout: conf.Duration(10 * time.Second),
		AuthManager:  test.NilAuthManager,
		WebRTCServer: flvServer,
		Parent:       &testParent{},
	}
	err := a.Initialize()
	require.NoError(t, err)
	defer a.Close()

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr}

	var list defs.APIFLVConnList
	httpRequest(t, hc, http.MethodGet, "http://localhost:9997/v3/flv/conns/list", nil, &list)
	require.Equal(t, 2, list.ItemCount)
	require.Equal(t, 1, list.PageCount)
	require.Len(t, list.Items, 2)

	var item defs.APIFLVConn
	httpRequest(t, hc, http.MethodGet, fmt.Sprintf("http://localhost:9997/v3/flv/conns/get/%s", id1), nil, &item)
	require.Equal(t, *flvServer.conns[id1], item)

	httpRequest(t, hc, http.MethodPost, fmt.Sprintf("http://localhost:9997/v3/flv/conns/kick/%s", id2), nil, nil)
	require.Equal(t, []uuid.UUID{id2}, flvServer.kicked)

	for _, ca := range []struct {
		method string
		url    string
		status int
	}{
		{http.MethodGet, "http://localhost:9997/v3/flv/conns/get/" + uuid.New().String(), http.StatusNotFound},
		{http.MethodPost, "http://localhost:9997/v3/flv/conns/kick/" + uuid.New().String(), http.StatusNotFound},
		{http.MethodGet, "http://localhost:9997/v3/flv/conns/get/notauuid", http.StatusBadRequest},
	} {
		req, err2 := http.NewRequest(ca.method, ca.url, nil)
		require.NoError(t, err2)
		res, err2 := hc.Do(req)
		require.NoError(t, err2)
		res.Body.Close()
		require.Equal(t, ca.status, res.StatusCode)
	}
}
