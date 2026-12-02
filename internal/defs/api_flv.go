package defs

import (
	"time"

	"github.com/google/uuid"
)

// APIFLVServer contains methods used by the API and Metrics server.
// It is implemented by the WebRTC server, that serves HTTP-FLV too.
type APIFLVServer interface {
	APIFLVConnsList() (*APIFLVConnList, error)
	APIFLVConnsGet(uuid.UUID) (*APIFLVConn, error)
	APIFLVConnsKick(uuid.UUID) error
}

// APIFLVConn is a HTTP-FLV connection.
type APIFLVConn struct {
	ID         uuid.UUID `json:"id"`
	Created    time.Time `json:"created"`
	RemoteAddr string    `json:"remoteAddr"`
	// requested path
	Path string `json:"path"`
	// path the connection is reading from.
	// It differs from path when path is an ABR path.
	SourcePath              string     `json:"sourcePath"`
	Query                   string     `json:"query"`
	User                    string     `json:"user"`
	ExpiresAt               *time.Time `json:"expiresAt"`
	UserAgent               string     `json:"userAgent"`
	OutboundBytes           uint64     `json:"outboundBytes"`
	OutboundFramesDiscarded uint64     `json:"outboundFramesDiscarded"`
}

// APIFLVConnList is a list of HTTP-FLV connections.
type APIFLVConnList struct {
	ItemCount int          `json:"itemCount"`
	PageCount int          `json:"pageCount"`
	Items     []APIFLVConn `json:"items"`
}
