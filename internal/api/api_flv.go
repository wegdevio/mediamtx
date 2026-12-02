package api //nolint:revive,dupl

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/servers/webrtc"
)

// flvServer returns the HTTP-FLV side of the WebRTC server, if any.
func (a *API) flvServer() defs.APIFLVServer {
	if interfaceIsEmpty(a.WebRTCServer) {
		return nil
	}
	s, _ := a.WebRTCServer.(defs.APIFLVServer)
	return s
}

func (a *API) onFLVConnsList(ctx *gin.Context) {
	data, err := a.flvServer().APIFLVConnsList()
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}

	data.ItemCount = len(data.Items)
	pageCount, err := paginate(&data.Items, ctx.Query("itemsPerPage"), ctx.Query("page"))
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	data.PageCount = pageCount

	ctx.JSON(http.StatusOK, data)
}

func (a *API) onFLVConnsGet(ctx *gin.Context) {
	id, err := uuid.Parse(ctx.Param("id"))
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}

	data, err := a.flvServer().APIFLVConnsGet(id)
	if err != nil {
		if errors.Is(err, webrtc.ErrFLVConnNotFound) {
			a.writeError(ctx, http.StatusNotFound, err)
		} else {
			a.writeError(ctx, http.StatusInternalServerError, err)
		}
		return
	}

	ctx.JSON(http.StatusOK, data)
}

func (a *API) onFLVConnsKick(ctx *gin.Context) {
	id, err := uuid.Parse(ctx.Param("id"))
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}

	err = a.flvServer().APIFLVConnsKick(id)
	if err != nil {
		if errors.Is(err, webrtc.ErrFLVConnNotFound) {
			a.writeError(ctx, http.StatusNotFound, err)
		} else {
			a.writeError(ctx, http.StatusInternalServerError, err)
		}
		return
	}

	a.writeOK(ctx)
}
