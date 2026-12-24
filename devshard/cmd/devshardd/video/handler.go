package video

import (
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"devshard/signing"
	"devshard/transport"
)

const (
	videoContentType = "video/mp4"
	videoPathPattern = "/sessions/:id/videos/:nonce"
	contentSuffix    = "/content"
)

// Owners tells who created an escrow, also after its session has ended.
type Owners interface {
	EscrowOwner(escrowID string) (string, error)
}

// Handler serves the videos of an escrow to its owner. A request is signed like any other request to a host, with the method and the path below the session in place of the body, so a signature opens one video only.
type Handler struct {
	library  *Library
	owners   Owners
	verifier signing.Verifier
}

// NewHandler returns the handler of the video routes.
func NewHandler(library *Library, owners Owners, verifier signing.Verifier) *Handler {
	return &Handler{library: library, owners: owners, verifier: verifier}
}

// Register mounts the video routes. The group needs no middleware: each handler checks the signature and that its signer owns the escrow.
func (h *Handler) Register(group *echo.Group) {
	group.GET(videoPathPattern, h.handleState)
	group.GET(videoPathPattern+contentSuffix, h.handleContent)
	group.DELETE(videoPathPattern, h.handleDelete)
}

func (h *Handler) handleState(c echo.Context) error {
	escrowID, nonce, err := h.authorize(c, "")
	if err != nil {
		return err
	}
	state, err := h.library.State(escrowID, nonce)
	if err != nil {
		return libraryHTTPError(err)
	}
	return c.JSON(http.StatusOK, state)
}

// handleContent serves the file whole or by range.
func (h *Handler) handleContent(c echo.Context) error {
	escrowID, nonce, err := h.authorize(c, contentSuffix)
	if err != nil {
		return err
	}
	file, err := h.library.Open(escrowID, nonce)
	if err != nil {
		return libraryHTTPError(err)
	}
	defer func() { _ = file.Close() }()
	c.Response().Header().Set(echo.HeaderContentType, videoContentType)
	http.ServeContent(c.Response(), c.Request(), "", time.Time{}, file)
	return nil
}

func (h *Handler) handleDelete(c echo.Context) error {
	escrowID, nonce, err := h.authorize(c, "")
	if err != nil {
		return err
	}
	if err := h.library.Delete(escrowID, nonce); err != nil {
		return libraryHTTPError(err)
	}
	return c.NoContent(http.StatusNoContent)
}

func (h *Handler) authorize(c echo.Context, suffix string) (string, uint64, error) {
	escrowID := c.Param("id")
	nonce, err := strconv.ParseUint(c.Param("nonce"), 10, 64)
	if err != nil {
		return "", 0, echo.NewHTTPError(http.StatusBadRequest, "the nonce is not a number")
	}
	header := c.Request().Header
	signature, signatureErr := hex.DecodeString(header.Get(transport.HeaderSignature))
	timestamp, timestampErr := strconv.ParseInt(header.Get(transport.HeaderTimestamp), 10, 64)
	if len(signature) == 0 || signatureErr != nil || timestampErr != nil {
		return "", 0, echo.NewHTTPError(http.StatusUnauthorized, "missing or malformed auth headers")
	}
	signed := SignedTarget(c.Request().Method, nonce, suffix)
	sender, err := transport.VerifyRequest(h.verifier, escrowID, signed, signature, timestamp, time.Now().Unix())
	if err != nil {
		return "", 0, echo.NewHTTPError(http.StatusUnauthorized, err.Error())
	}
	owner, err := h.owners.EscrowOwner(escrowID)
	if err != nil {
		return "", 0, echo.NewHTTPError(http.StatusNotFound, "session not found")
	}
	if owner == "" || sender != owner {
		return "", 0, echo.NewHTTPError(http.StatusForbidden, "restricted to escrow owner")
	}
	return escrowID, nonce, nil
}

// SignedTarget is what the escrow owner signs to reach a video, such as "GET /videos/42/content".
func SignedTarget(method string, nonce uint64, suffix string) []byte {
	return []byte(method + " /videos/" + strconv.FormatUint(nonce, 10) + suffix)
}

func libraryHTTPError(err error) error {
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrNotReady):
		return echo.NewHTTPError(http.StatusNotFound, err.Error())
	case errors.Is(err, ErrStillRunning):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	default:
		return echo.NewHTTPError(http.StatusInternalServerError, "the host cannot read its videos").SetInternal(err)
	}
}
