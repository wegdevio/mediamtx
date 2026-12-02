package metrics

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/test"
)

// dummyFLVServer is a WebRTC server that serves HTTP-FLV too.
type dummyFLVServer struct {
	emptyWebRTCServer
	conns []defs.APIFLVConn
}

func (s dummyFLVServer) APIFLVConnsList() (*defs.APIFLVConnList, error) {
	return &defs.APIFLVConnList{Items: s.conns}, nil
}

func (dummyFLVServer) APIFLVConnsGet(uuid.UUID) (*defs.APIFLVConn, error) {
	panic("unused")
}

func (dummyFLVServer) APIFLVConnsKick(uuid.UUID) error {
	panic("unused")
}

func TestFLVConns(t *testing.T) {
	id1 := uuid.MustParse("11111111-58cc-4372-a567-0e02b2c3d479")
	id2 := uuid.MustParse("22222222-58cc-4372-a567-0e02b2c3d479")

	conns := []defs.APIFLVConn{
		{
			ID:                      id1,
			Created:                 time.Unix(1764662400, 0),
			Path:                    "app/table",
			SourcePath:              "pull/app/table_hdx",
			OutboundBytes:           187,
			OutboundFramesDiscarded: 12,
		},
		{
			ID:            id2,
			Created:       time.Unix(1764662460, 0),
			Path:          "mypath",
			SourcePath:    "mypath",
			OutboundBytes: 5,
		},
	}

	line1 := `{id="11111111-58cc-4372-a567-0e02b2c3d479",path="app/table",sourcePath="pull/app/table_hdx"}`
	line2 := `{id="22222222-58cc-4372-a567-0e02b2c3d479",path="mypath",sourcePath="mypath"}`

	for _, ca := range []struct {
		name   string
		server defs.APIWebRTCServer
		query  string
		out    string
	}{
		{
			"conns",
			&dummyFLVServer{conns: conns},
			"?type=flv_conns",
			"# HTTP-FLV connections\n" +
				"flv_conns" + line1 + " 1\n" +
				"flv_conns_created_timestamp_seconds" + line1 + " 1764662400\n" +
				"flv_conns_outbound_bytes" + line1 + " 187\n" +
				"flv_conns_outbound_frames_discarded" + line1 + " 12\n" +
				"flv_conns" + line2 + " 1\n" +
				"flv_conns_created_timestamp_seconds" + line2 + " 1764662460\n" +
				"flv_conns_outbound_bytes" + line2 + " 5\n" +
				"flv_conns_outbound_frames_discarded" + line2 + " 0\n" +
				"\n",
		},
		{
			"filter",
			&dummyFLVServer{conns: conns},
			"?flv_conn=22222222-58cc-4372-a567-0e02b2c3d479",
			"# HTTP-FLV connections\n" +
				"flv_conns" + line2 + " 1\n" +
				"flv_conns_created_timestamp_seconds" + line2 + " 1764662460\n" +
				"flv_conns_outbound_bytes" + line2 + " 5\n" +
				"flv_conns_outbound_frames_discarded" + line2 + " 0\n" +
				"\n",
		},
		{
			"no conns",
			&dummyFLVServer{},
			"?type=flv_conns",
			"# HTTP-FLV connections\n" +
				"flv_conns 0\n" +
				"flv_conns_created_timestamp_seconds 0\n" +
				"flv_conns_outbound_bytes 0\n" +
				"flv_conns_outbound_frames_discarded 0\n" +
				"\n",
		},
		{
			// a WebRTC server without HTTP-FLV
			"unsupported",
			&emptyWebRTCServer{},
			"?type=flv_conns",
			"",
		},
	} {
		t.Run(ca.name, func(t *testing.T) {
			m := Metrics{
				Address:      "localhost:9998",
				AllowOrigins: []string{"*"},
				ReadTimeout:  conf.Duration(10 * time.Second),
				WriteTimeout: conf.Duration(10 * time.Second),
				AuthManager:  test.NilAuthManager,
				Parent:       test.NilLogger,
			}
			err := m.Initialize()
			require.NoError(t, err)
			defer m.Close()

			m.SetPathManager(&dummyPathManager{})
			m.SetWebRTCServer(ca.server)

			tr := &http.Transport{}
			defer tr.CloseIdleConnections()
			hc := &http.Client{Transport: tr}

			res, err := hc.Get("http://localhost:9998/metrics" + ca.query)
			require.NoError(t, err)
			defer res.Body.Close()
			require.Equal(t, http.StatusOK, res.StatusCode)

			byts, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Equal(t, ca.out, string(byts))
		})
	}
}
