package auth

import (
	"crypto/md5" //nolint:gosec
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bluenviron/mediamtx/internal/conf"
)

// timeNow is replaced in tests.
var timeNow = time.Now

// SignStreamName returns the stream name that is covered by the signature,
// which is the whole path name prefixed with a slash.
func SignStreamName(path string) string {
	return "/" + path
}

// SignTxTime encodes an expiration time into a txTime parameter.
func SignTxTime(expire time.Time) string {
	return strings.ToUpper(strconv.FormatInt(expire.Unix(), 16))
}

// SignTxSecret computes the txSecret parameter of a signed URL.
// This is the CDN-style scheme used by Tencent Cloud CSS:
// txSecret = hex(MD5(key + streamName + txTime)),
// where streamName is the whole path name prefixed with a slash.
func SignTxSecret(key string, streamName string, txTime string) string {
	sum := md5.Sum([]byte(key + streamName + txTime)) //nolint:gosec
	return hex.EncodeToString(sum[:])
}

func (m *Manager) authenticateSign(req *Request) (*Result, error) {
	if matchesPermission(m.SignExclude, req) {
		return &Result{User: req.Credentials.User}, nil
	}

	// the signature doesn't cover the action, therefore it is accepted for reading only.
	// Otherwise, a play URL would allow to publish too.
	switch req.Action {
	case conf.AuthActionRead, conf.AuthActionPlayback:
	default:
		return nil, fmt.Errorf("action '%s' cannot be authenticated with a signed URL", req.Action)
	}

	q, err := url.ParseQuery(req.Query)
	if err != nil {
		return nil, fmt.Errorf("invalid query: %w", err)
	}

	// reject duplicated parameters, since proxies and servers may pick different ones.
	if len(q["txTime"]) != 1 || len(q["txSecret"]) != 1 {
		return nil, fmt.Errorf("signature not provided")
	}

	txTime := q["txTime"][0]

	expire, err := strconv.ParseInt(txTime, 16, 64)
	if err != nil || expire < 0 {
		return nil, fmt.Errorf("invalid txTime")
	}

	got, err := hex.DecodeString(q["txSecret"][0])
	if err != nil {
		return nil, fmt.Errorf("invalid signature")
	}

	// txTime is hashed as received, since signers may use either upper or lower case.
	want, _ := hex.DecodeString(SignTxSecret(m.SignKey, SignStreamName(req.Path), txTime))

	// check the signature before the expiration, in order not to
	// disclose anything about unsigned parameters.
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return nil, fmt.Errorf("invalid signature")
	}

	// the URL is valid until txTime + SignExpiry.
	if expire > math.MaxInt64-int64(m.SignExpiry) || !timeNow().Before(time.Unix(expire+int64(m.SignExpiry), 0)) {
		return nil, fmt.Errorf("signature expired")
	}

	return &Result{User: req.Credentials.User}, nil
}
