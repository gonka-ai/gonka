package session

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"devshard/cmd/devshardd/video"
	"devshard/signing"
	"devshard/storage"
	"devshard/transport"
	"devshard/types"
)

// Test flow:
//  1. Register a manager with a video library, for an escrow whose session is stored and already settled.
//  2. Ask for a video as the creator and as a host of the group.
//  3. Assert the creator gets through to the library, the host does not, and an escrow id in another spelling is refused as on every session route.
func TestVideosAreReachableByTheCreatorAfterSettlement(t *testing.T) {
	const escrowID = "9801"
	manager, store, creator, hosts := setupBindTestGroupSignedBy(t, escrowID, 1)
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: escrowID, EpochID: 7, Version: "v6", CreatorAddr: creator.Address(),
		Config: types.SessionConfig{}, Group: []types.SlotAssignment{{SlotID: 0, ValidatorAddress: hosts[0].Address()}},
	}))
	require.NoError(t, store.MarkSettled(escrowID))
	library, err := video.NewLibrary(t.TempDir(), 1, time.Hour)
	require.NoError(t, err)
	manager.SetVideos(library)
	server := echo.New()
	manager.Register(server.Group(""))

	ask := func(signer *signing.Secp256k1Signer, escrowInPath string) int {
		now := time.Now().Unix()
		signature, err := transport.SignRequest(signer, escrowID, video.SignedTarget(http.MethodGet, 7, ""), now)
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodGet, "/sessions/"+escrowInPath+"/videos/7", nil)
		request.Header.Set(transport.HeaderSignature, hex.EncodeToString(signature))
		request.Header.Set(transport.HeaderTimestamp, strconv.FormatInt(now, 10))
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request)
		return recorder.Code
	}
	require.Equal(t, http.StatusNotFound, ask(creator, escrowID), "the creator is let in and the library has no such video")
	require.Equal(t, http.StatusForbidden, ask(hosts[0], escrowID))
	require.Equal(t, http.StatusBadRequest, ask(creator, "0"+escrowID))
}
