package auth

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
)

func TestSignTxSecret(t *testing.T) {
	// md5("somekey" + "/app/stream" + "6B49D200"), computed with md5
	require.Equal(t, "6B49D200", SignTxTime(time.Unix(1800000000, 0)))
	require.Equal(t, "/pull/app/stream", SignStreamName("pull/app/stream"))
	require.Equal(t, "/stream", SignStreamName("stream"))
	require.Equal(t, "30d633fbb4f198db4cc5020ae05de644", SignTxSecret("somekey", "/app/stream", "6B49D200"))
}

func TestAuthSignExpiry(t *testing.T) {
	const key = "testkey"
	now := time.Unix(1800000000, 0)
	timeNow = func() time.Time { return now }
	defer func() { timeNow = time.Now }()

	for _, ca := range []struct {
		name   string
		expiry int
		txTime string
		ok     bool
	}{
		{"no expiry, future", 0, SignTxTime(now.Add(time.Second)), true},
		{"no expiry, now", 0, SignTxTime(now), false},
		{"within expiry", 60, SignTxTime(now.Add(-59 * time.Second)), true},
		{"at expiry", 60, SignTxTime(now.Add(-60 * time.Second)), false},
		{"past expiry", 60, SignTxTime(now.Add(-61 * time.Second)), false},
		{"overflow", 60, "7FFFFFFFFFFFFFFF", false},
	} {
		t.Run(ca.name, func(t *testing.T) {
			m := &Manager{
				Method:     conf.AuthMethodSign,
				SignKey:    key,
				SignExpiry: ca.expiry,
			}
			m.Initialize()

			_, err := m.Authenticate(&Request{
				Action:      conf.AuthActionRead,
				Path:        "app/stream",
				Query:       "txSecret=" + SignTxSecret(key, "/app/stream", ca.txTime) + "&txTime=" + ca.txTime,
				Protocol:    ProtocolWebRTC,
				Credentials: &Credentials{},
				IP:          net.ParseIP("127.0.0.1"),
			})
			if ca.ok {
				require.Nil(t, err)
			} else {
				require.NotNil(t, err)
			}
		})
	}
}

func TestAuthSign(t *testing.T) {
	const key = "testkey"
	now := time.Unix(1800000000, 0)
	timeNow = func() time.Time { return now }
	defer func() { timeNow = time.Now }()

	future := SignTxTime(now.Add(60 * time.Second))
	past := SignTxTime(now.Add(-1 * time.Second))

	m := &Manager{
		Method:  conf.AuthMethodSign,
		SignKey: key,
		SignExclude: []conf.AuthInternalUserPermission{
			{Action: conf.AuthActionAPI},
		},
	}
	m.Initialize()

	query := func(k string, stream string, txTime string) string {
		return fmt.Sprintf("start=low&txSecret=%s&txTime=%s", SignTxSecret(k, stream, txTime), txTime)
	}

	for _, ca := range []struct {
		name   string
		action conf.AuthAction
		path   string
		query  string
		ok     bool
	}{
		{"valid", conf.AuthActionRead, "app/stream", query(key, "/app/stream", future), true},
		{"valid, nested path", conf.AuthActionRead, "pull/app/stream", query(key, "/pull/app/stream", future), true},
		{
			"valid, lowercase txTime", conf.AuthActionRead, "app/stream",
			query(key, "/app/stream", strings.ToLower(future)), true,
		},
		{"expired", conf.AuthActionRead, "app/stream", query(key, "/app/stream", past), false},
		{"other stream", conf.AuthActionRead, "app/other", query(key, "/app/stream", future), false},
		{"other app", conf.AuthActionRead, "app2/stream", query(key, "/app/stream", future), false},
		{"other prefix", conf.AuthActionRead, "pull/app/stream", query(key, "/app/stream", future), false},
		{"stream name only", conf.AuthActionRead, "app/stream", query(key, "stream", future), false},
		{"no leading slash", conf.AuthActionRead, "app/stream", query(key, "app/stream", future), false},
		{"publish", conf.AuthActionPublish, "app/stream", query(key, "/app/stream", future), false},
		{
			"tampered txTime", conf.AuthActionRead, "app/stream",
			fmt.Sprintf("txSecret=%s&txTime=%s",
				SignTxSecret(key, "/app/stream", future), SignTxTime(now.Add(time.Hour))), false,
		},
		{"wrong key", conf.AuthActionRead, "app/stream", query("other", "/app/stream", future), false},
		{"missing", conf.AuthActionRead, "app/stream", "", false},
		{"bad hex", conf.AuthActionRead, "app/stream", "txSecret=zz&txTime=" + future, false},
		{"bad txTime", conf.AuthActionRead, "app/stream", query(key, "/app/stream", "xyz"), false},
		{
			"duplicated", conf.AuthActionRead, "app/stream",
			query(key, "/app/stream", future) + "&txTime=" + future, false,
		},
		{"excluded action", conf.AuthActionAPI, "", "", true},
		{"non-excluded global action", conf.AuthActionMetrics, "", "", false},
	} {
		t.Run(ca.name, func(t *testing.T) {
			_, err := m.Authenticate(&Request{
				Action:               ca.action,
				Path:                 ca.path,
				Query:                ca.query,
				Protocol:             ProtocolWebRTC,
				Credentials:          &Credentials{},
				IP:                   net.ParseIP("127.0.0.1"),
				EnableAskCredentials: true,
			})
			if ca.ok {
				require.Nil(t, err)
			} else {
				require.NotNil(t, err)
				require.False(t, err.AskCredentials)
			}
		})
	}
}
