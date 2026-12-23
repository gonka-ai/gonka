package public

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"decentralized-api/cosmosclient"
	"decentralized-api/internal/authzcache"
	"decentralized-api/poc/artifacts"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/labstack/echo/v4"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type proofQueryServer struct {
	types.UnimplementedQueryServer
	pubkeyB64     string
	unknown       bool
	unavailable   bool
	accountCalls  atomic.Int64
	granteesCalls atomic.Int64
}

func (s *proofQueryServer) GranteesByMessageType(context.Context, *types.QueryGranteesByMessageTypeRequest) (*types.QueryGranteesByMessageTypeResponse, error) {
	s.granteesCalls.Add(1)
	return &types.QueryGranteesByMessageTypeResponse{}, nil
}

func (s *proofQueryServer) AccountByAddress(_ context.Context, req *types.QueryAccountByAddressRequest) (*types.QueryAccountByAddressResponse, error) {
	s.accountCalls.Add(1)
	if s.unavailable {
		return nil, status.Error(codes.Unavailable, "node down")
	}
	if s.unknown {
		return nil, status.Error(codes.NotFound, "account not found")
	}
	return &types.QueryAccountByAddressResponse{Pubkey: s.pubkeyB64}, nil
}

func newProofQueryClient(t *testing.T, server types.QueryServer) (types.QueryClient, func()) {
	t.Helper()

	listener := bufconn.Listen(1024 * 1024)
	grpcServer := grpc.NewServer()
	types.RegisterQueryServer(grpcServer, server)
	go func() {
		_ = grpcServer.Serve(listener)
	}()

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	if err != nil {
		t.Fatalf("grpc dial failed: %v", err)
	}

	return types.NewQueryClient(conn), func() {
		_ = conn.Close()
		grpcServer.Stop()
		_ = listener.Close()
	}
}

func TestBuildPocProofsSignPayload(t *testing.T) {
	rootHash := make([]byte, 32)
	for i := range rootHash {
		rootHash[i] = byte(i)
	}

	req := &PocProofsRequest{
		PocStageStartBlockHeight: 12345,
		ModelId:                  "model-a",
		RootHash:                 base64.StdEncoding.EncodeToString(rootHash),
		Count:                    50000,
		LeafIndices:              []StringUint32{0, 42, 999},
		ValidatorAddress:         "gonka1validator",
		ValidatorSignerAddress:   "gonka1signer",
		Timestamp:                1700000000000000000,
	}

	payload := buildPocProofsSignPayload(req, rootHash)

	// Verify payload is 64 bytes (hex-encoded SHA256 hash)
	assert.Len(t, payload, 64)

	// Manually construct expected payload to verify format.
	// Variable-length string fields are length-prefixed (LE32) so distinct
	// semantic tuples cannot collide.
	buf := new(bytes.Buffer)
	binary.Write(buf, binary.LittleEndian, int64(12345))
	binary.Write(buf, binary.LittleEndian, uint32(len("model-a")))
	buf.WriteString("model-a")
	buf.Write(rootHash)
	binary.Write(buf, binary.LittleEndian, uint32(50000))
	binary.Write(buf, binary.LittleEndian, uint32(3)) // num_leaf_indices
	binary.Write(buf, binary.LittleEndian, uint32(0))
	binary.Write(buf, binary.LittleEndian, uint32(42))
	binary.Write(buf, binary.LittleEndian, uint32(999))
	binary.Write(buf, binary.LittleEndian, int64(1700000000000000000))
	binary.Write(buf, binary.LittleEndian, uint32(len("gonka1validator")))
	buf.WriteString("gonka1validator")
	binary.Write(buf, binary.LittleEndian, uint32(len("gonka1signer")))
	buf.WriteString("gonka1signer")

	expectedHash := sha256.Sum256(buf.Bytes())
	expectedHex := fmt.Sprintf("%x", expectedHash)
	assert.Equal(t, expectedHex, string(payload))
}

func TestBuildPocProofsByNonceSignPayload(t *testing.T) {
	rootHash := make([]byte, 32)
	for i := range rootHash {
		rootHash[i] = byte(i)
	}

	req := &PocProofsByNonceRequest{
		PocStageStartBlockHeight: 12345,
		ModelId:                  "model-a",
		RootHash:                 base64.StdEncoding.EncodeToString(rootHash),
		Count:                    50000,
		Nonces:                   []StringInt32{0, 42, -7},
		ValidatorAddress:         "gonka1validator",
		ValidatorSignerAddress:   "gonka1signer",
		Timestamp:                1700000000000000000,
	}

	payload := buildPocProofsByNonceSignPayload(req, rootHash)
	assert.Len(t, payload, 64)

	buf := new(bytes.Buffer)
	binary.Write(buf, binary.LittleEndian, uint32(len("poc-proofs-by-nonce-v1")))
	buf.WriteString("poc-proofs-by-nonce-v1")
	binary.Write(buf, binary.LittleEndian, int64(12345))
	binary.Write(buf, binary.LittleEndian, uint32(len("model-a")))
	buf.WriteString("model-a")
	buf.Write(rootHash)
	binary.Write(buf, binary.LittleEndian, uint32(50000))
	binary.Write(buf, binary.LittleEndian, uint32(3)) // num_nonces
	binary.Write(buf, binary.LittleEndian, int32(0))
	binary.Write(buf, binary.LittleEndian, int32(42))
	binary.Write(buf, binary.LittleEndian, int32(-7))
	binary.Write(buf, binary.LittleEndian, int64(1700000000000000000))
	binary.Write(buf, binary.LittleEndian, uint32(len("gonka1validator")))
	buf.WriteString("gonka1validator")
	binary.Write(buf, binary.LittleEndian, uint32(len("gonka1signer")))
	buf.WriteString("gonka1signer")

	expectedHash := sha256.Sum256(buf.Bytes())
	expectedHex := fmt.Sprintf("%x", expectedHash)
	assert.Equal(t, expectedHex, string(payload))
}

func TestPocProofsByNonceSignatureRejectsLeafIndexReplay(t *testing.T) {
	rootHash := make([]byte, 32)
	privKey := secp256k1.GenPrivKey()
	pubKeyB64 := base64.StdEncoding.EncodeToString(privKey.PubKey().Bytes())

	leafReq := &PocProofsRequest{
		PocStageStartBlockHeight: 100,
		ModelId:                  "model-a",
		RootHash:                 base64.StdEncoding.EncodeToString(rootHash),
		Count:                    10,
		LeafIndices:              []StringUint32{1, 2},
		ValidatorAddress:         "validator-address",
		ValidatorSignerAddress:   "validator-address",
		Timestamp:                StringInt64(time.Now().UnixNano()),
	}
	signature, err := privKey.Sign(buildPocProofsSignPayload(leafReq, rootHash))
	assert.NoError(t, err)

	nonceReq := &PocProofsByNonceRequest{
		PocStageStartBlockHeight: leafReq.PocStageStartBlockHeight,
		ModelId:                  leafReq.ModelId,
		RootHash:                 leafReq.RootHash,
		Count:                    leafReq.Count,
		Nonces:                   []StringInt32{1, 2},
		ValidatorAddress:         leafReq.ValidatorAddress,
		ValidatorSignerAddress:   leafReq.ValidatorSignerAddress,
		Timestamp:                leafReq.Timestamp,
		Signature:                base64.StdEncoding.EncodeToString(signature),
	}

	assert.Error(t, verifyPocProofsByNonceSignatureWithPubkey(nonceReq, rootHash, pubKeyB64))
}

func TestStringInt64_UnmarshalJSON(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected int64
	}{
		{"number", `12345`, 12345},
		{"string", `"12345"`, 12345},
		{"large number", `1700000000000000000`, 1700000000000000000},
		{"large string", `"1700000000000000000"`, 1700000000000000000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var s StringInt64
			err := json.Unmarshal([]byte(tc.input), &s)
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, int64(s))
		})
	}
}

func TestStringUint32_UnmarshalJSON(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected uint32
	}{
		{"number", `12345`, 12345},
		{"string", `"12345"`, 12345},
		{"zero", `0`, 0},
		{"zero string", `"0"`, 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var s StringUint32
			err := json.Unmarshal([]byte(tc.input), &s)
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, uint32(s))
		})
	}
}

func TestVerifyPocProofsSignatureWithPubkey_InvalidSignatureEncoding(t *testing.T) {
	rootHash := make([]byte, 32)
	req := &PocProofsRequest{
		Signature: "not-valid-base64!!!",
	}

	err := verifyPocProofsSignatureWithPubkey(req, rootHash, base64.StdEncoding.EncodeToString([]byte("pubkey")))
	assert.Error(t, err)
}

func TestVerifyPocProofsSignatureWithPubkey_InvalidPubkeyEncoding(t *testing.T) {
	rootHash := make([]byte, 32)
	req := &PocProofsRequest{
		Signature: base64.StdEncoding.EncodeToString([]byte("somesig")),
	}

	err := verifyPocProofsSignatureWithPubkey(req, rootHash, "not-valid-base64!!!")
	assert.Error(t, err)
}

func TestVerifyPocProofsSignatureWithPubkey_InvalidSignature(t *testing.T) {
	rootHash := make([]byte, 32)
	req := &PocProofsRequest{
		Signature: base64.StdEncoding.EncodeToString([]byte("somesig")),
	}

	// Valid base64 but invalid secp256k1 pubkey
	err := verifyPocProofsSignatureWithPubkey(req, rootHash, base64.StdEncoding.EncodeToString([]byte("pubkey")))
	assert.Error(t, err)
}

func TestPocProofsRequest_MaxLeafIndices(t *testing.T) {
	// Verify the constant is set correctly
	assert.Equal(t, 500, maxLeafIndicesPerRequest)
}

// TestBuildPocProofsSignPayload_KotlinCompatibility verifies the payload matches
// what Kotlin's buildPocProofsSignPayload produces with the same inputs.
func TestBuildPocProofsSignPayload_KotlinCompatibility(t *testing.T) {
	rootHash := make([]byte, 32)
	for i := range rootHash {
		rootHash[i] = byte(i)
	}

	req := &PocProofsRequest{
		PocStageStartBlockHeight: 45,
		ModelId:                  "model-a",
		RootHash:                 base64.StdEncoding.EncodeToString(rootHash),
		Count:                    100,
		LeafIndices:              []StringUint32{0, 1, 2},
		ValidatorAddress:         "gonka1test",
		ValidatorSignerAddress:   "gonka1test",
		Timestamp:                1768556941222626000,
	}

	payload := buildPocProofsSignPayload(req, rootHash)

	// Verify it's 64 bytes (hex string)
	assert.Len(t, payload, 64, "Payload should be 64 bytes (hex string)")

	// Verify the binary structure is correct by rebuilding manually with
	// length-prefixed variable fields. Must mirror the Kotlin signer.
	buf := new(bytes.Buffer)
	binary.Write(buf, binary.LittleEndian, int64(45))
	binary.Write(buf, binary.LittleEndian, uint32(len("model-a")))
	buf.WriteString("model-a")
	buf.Write(rootHash)
	binary.Write(buf, binary.LittleEndian, uint32(100))
	binary.Write(buf, binary.LittleEndian, uint32(3)) // num_leaf_indices
	binary.Write(buf, binary.LittleEndian, uint32(0))
	binary.Write(buf, binary.LittleEndian, uint32(1))
	binary.Write(buf, binary.LittleEndian, uint32(2))
	binary.Write(buf, binary.LittleEndian, int64(1768556941222626000))
	binary.Write(buf, binary.LittleEndian, uint32(len("gonka1test")))
	buf.WriteString("gonka1test")
	binary.Write(buf, binary.LittleEndian, uint32(len("gonka1test")))
	buf.WriteString("gonka1test")

	expectedHash := sha256.Sum256(buf.Bytes())
	expectedHex := fmt.Sprintf("%x", expectedHash)
	assert.Equal(t, expectedHex, string(payload), "Hex payload mismatch")
}

func TestGetPocArtifactsState_RequiresModelID(t *testing.T) {
	server := &Server{artifactStore: artifacts.NewManagedArtifactStore(t.TempDir(), 3)}
	defer server.artifactStore.Close()

	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/v1/poc/artifacts/state?height=100", nil)
	rec := httptest.NewRecorder()

	err := server.getPocArtifactsState(e.NewContext(req, rec))
	assert.Error(t, err)
}

func TestGetPocArtifactsState_UsesModelScopedStore(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	store.ActivateStage(100)

	modelStore, err := store.GetOrCreateStore(100, "org/model-a")
	assert.NoError(t, err)
	assert.NoError(t, modelStore.AddWithNode(1, []byte("artifact-a"), ""))
	assert.NoError(t, modelStore.Flush())

	otherStore, err := store.GetOrCreateStore(100, "model-b")
	assert.NoError(t, err)
	assert.NoError(t, otherStore.AddWithNode(2, []byte("artifact-b"), ""))
	assert.NoError(t, otherStore.Flush())

	server := &Server{artifactStore: store}
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/v1/poc/artifacts/state?height=100&model_id=org%2Fmodel-a", nil)
	rec := httptest.NewRecorder()

	err = server.getPocArtifactsState(e.NewContext(req, rec))
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp PocArtifactsStateResponse
	assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, int64(100), resp.PocStageStartBlockHeight)
	assert.Equal(t, "org/model-a", resp.ModelId)
	assert.Equal(t, uint32(1), resp.Count)
	assert.NotEmpty(t, resp.RootHash)
}

func TestGetPocArtifactsState_ReportsTreeDepth25(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	store.ActivateStage(100)

	modelStore, err := store.GetOrCreateStore(100, "org/model-a")
	assert.NoError(t, err)
	assert.NoError(t, modelStore.AddWithNode(1, []byte("artifact-prefill"), ""))
	assert.NoError(t, modelStore.AddWithNode(1<<24, []byte("artifact-depth-25"), ""))
	assert.NoError(t, modelStore.Flush())

	_, _, depth, err := modelStore.GetFlushedSnapshot()
	assert.NoError(t, err)
	assert.Equal(t, uint32(25), depth)

	server := &Server{artifactStore: store}
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/v1/poc/artifacts/state?height=100&model_id=org%2Fmodel-a", nil)
	rec := httptest.NewRecorder()

	err = server.getPocArtifactsState(e.NewContext(req, rec))
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp PocArtifactsStateResponse
	assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, uint32(25), resp.TreeDepth)
}

func TestGetPocArtifactsState_MissingFlushedSnapshotReturns500(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	store.ActivateStage(100)

	modelStore, err := store.GetOrCreateStore(100, "org/model-a")
	assert.NoError(t, err)
	assert.NoError(t, modelStore.AddWithNode(1, []byte("artifact-a"), ""))
	assert.NoError(t, modelStore.Flush())

	smstStore, ok := modelStore.(*artifacts.SMSTArtifactStore)
	assert.True(t, ok)
	deletePublishedFlushedRoot(t, smstStore)

	server := &Server{artifactStore: store}
	e := echo.New()
	e.GET("/v1/poc/artifacts/state", server.getPocArtifactsState)
	req := httptest.NewRequest(http.MethodGet, "/v1/poc/artifacts/state?height=100&model_id=org%2Fmodel-a", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestGetPocArtifactsState_RestartEmptyArtifactsDataReturns500(t *testing.T) {
	dir := t.TempDir()
	store := artifacts.NewManagedArtifactStore(dir, 3)
	store.ActivateStage(100)

	modelStore, err := store.GetOrCreateStore(100, "org/model-a")
	assert.NoError(t, err)
	assert.NoError(t, modelStore.AddWithNode(1, []byte("artifact-a"), ""))
	assert.NoError(t, modelStore.Flush())
	assert.NoError(t, store.Close())

	dataPath := filepath.Join(dir, "100", url.PathEscape("org/model-a"), "artifacts.data")
	assert.NoError(t, os.Truncate(dataPath, 0))

	restarted := artifacts.NewManagedArtifactStore(dir, 3)
	defer restarted.Close()

	server := &Server{artifactStore: restarted}
	e := echo.New()
	e.GET("/v1/poc/artifacts/state", server.getPocArtifactsState)
	req := httptest.NewRequest(http.MethodGet, "/v1/poc/artifacts/state?height=100&model_id=org%2Fmodel-a", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestGetPocArtifactsState_MissingModelDirectoryReturns404(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	server := &Server{artifactStore: store}
	e := echo.New()
	e.GET("/v1/poc/artifacts/state", server.getPocArtifactsState)
	req := httptest.NewRequest(http.MethodGet, "/v1/poc/artifacts/state?height=100&model_id=org%2Fmissing-model", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func deletePublishedFlushedRoot(t *testing.T, store *artifacts.SMSTArtifactStore) {
	t.Helper()
	v := reflect.ValueOf(store).Elem()

	publishedField := v.FieldByName("publishedCount")
	if !publishedField.IsValid() {
		t.Fatal("publishedCount field missing")
	}
	publishedCount := *(*uint32)(unsafe.Pointer(publishedField.UnsafeAddr()))
	if publishedCount == 0 {
		t.Fatal("publishedCount is 0; nothing to delete")
	}

	rootsField := v.FieldByName("flushedRoots")
	if !rootsField.IsValid() {
		t.Fatal("flushedRoots field missing")
	}
	roots := reflect.NewAt(rootsField.Type(), unsafe.Pointer(rootsField.UnsafeAddr())).Elem()
	key := reflect.ValueOf(publishedCount)
	if !roots.MapIndex(key).IsValid() {
		t.Fatalf("flushedRoots[%d] missing before delete", publishedCount)
	}
	roots.SetMapIndex(key, reflect.Value{})
	if roots.MapIndex(key).IsValid() {
		t.Fatalf("flushedRoots[%d] still present after delete", publishedCount)
	}
}

func TestPostPocProofs_UsesModelScopedStore(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	store.ActivateStage(100)

	modelAStore, err := store.GetOrCreateStore(100, "model-a")
	assert.NoError(t, err)
	assert.NoError(t, modelAStore.AddWithNode(1, []byte{1, 2, 3, 4}, ""))
	assert.NoError(t, modelAStore.Flush())
	modelACount, modelARoot, _, err := modelAStore.GetFlushedSnapshot()
	assert.NoError(t, err)

	modelBStore, err := store.GetOrCreateStore(100, "model-b")
	assert.NoError(t, err)
	assert.NoError(t, modelBStore.AddWithNode(2, []byte{5, 6, 7, 8}, ""))
	assert.NoError(t, modelBStore.Flush())
	_, modelBRoot, _, err := modelBStore.GetFlushedSnapshot()
	assert.NoError(t, err)
	assert.False(t, bytes.Equal(modelARoot, modelBRoot))

	privKey := secp256k1.GenPrivKey()
	pubKeyB64 := base64.StdEncoding.EncodeToString(privKey.PubKey().Bytes())
	validatorAddress := sdk.AccAddress(privKey.PubKey().Address()).String()
	queryClient, cleanup := newProofQueryClient(t, &proofQueryServer{pubkeyB64: pubKeyB64})
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)
	mockRecorder.On("GetSignerAddress").Return("participant-signer")
	mockRecorder.On("SignBytes", mock.Anything).Return([]byte("response-signature"), nil)

	server := &Server{
		artifactStore: store,
		recorder:      mockRecorder,
		authzCache:    authzcache.NewAuthzCache(mockRecorder),
	}

	reqBody := &PocProofsRequest{
		PocStageStartBlockHeight: 100,
		ModelId:                  "model-a",
		RootHash:                 base64.StdEncoding.EncodeToString(modelARoot),
		Count:                    StringUint32(modelACount),
		LeafIndices:              []StringUint32{0},
		ValidatorAddress:         validatorAddress,
		ValidatorSignerAddress:   validatorAddress,
		Timestamp:                StringInt64(time.Now().UnixNano()),
	}
	signature, err := privKey.Sign(buildPocProofsSignPayload(reqBody, modelARoot))
	assert.NoError(t, err)
	reqBody.Signature = base64.StdEncoding.EncodeToString(signature)

	body, err := json.Marshal(reqBody)
	assert.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/v1/poc/proofs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e := echo.New()

	err = server.postPocProofs(e.NewContext(req, rec))
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp PocProofsResponse
	assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Len(t, resp.Proofs, 1)
	assert.Equal(t, uint32(0), resp.Proofs[0].LeafIndex)
	mockRecorder.AssertExpectations(t)
}

func TestPostPocProofsByNonce_UsesModelScopedStore(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	store.ActivateStage(100)

	modelAStore, err := store.GetOrCreateStore(100, "model-a")
	assert.NoError(t, err)
	assert.NoError(t, modelAStore.AddWithNode(10, []byte{1, 2, 3, 4}, ""))
	assert.NoError(t, modelAStore.AddWithNode(30, []byte{5, 6, 7, 8}, ""))
	assert.NoError(t, modelAStore.Flush())
	modelACount, modelARoot, _, err := modelAStore.GetFlushedSnapshot()
	assert.NoError(t, err)

	modelBStore, err := store.GetOrCreateStore(100, "model-b")
	assert.NoError(t, err)
	assert.NoError(t, modelBStore.AddWithNode(10, []byte{9, 10, 11, 12}, ""))
	assert.NoError(t, modelBStore.Flush())
	_, modelBRoot, _, err := modelBStore.GetFlushedSnapshot()
	assert.NoError(t, err)
	assert.False(t, bytes.Equal(modelARoot, modelBRoot))

	privKey := secp256k1.GenPrivKey()
	pubKeyB64 := base64.StdEncoding.EncodeToString(privKey.PubKey().Bytes())
	validatorAddress := sdk.AccAddress(privKey.PubKey().Address()).String()
	queryClient, cleanup := newProofQueryClient(t, &proofQueryServer{pubkeyB64: pubKeyB64})
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)
	mockRecorder.On("GetSignerAddress").Return("participant-signer")
	mockRecorder.On("SignBytes", mock.Anything).Return([]byte("response-signature"), nil)

	server := &Server{
		artifactStore: store,
		recorder:      mockRecorder,
		authzCache:    authzcache.NewAuthzCache(mockRecorder),
	}

	reqBody := &PocProofsByNonceRequest{
		PocStageStartBlockHeight: 100,
		ModelId:                  "model-a",
		RootHash:                 base64.StdEncoding.EncodeToString(modelARoot),
		Count:                    StringUint32(modelACount),
		Nonces:                   []StringInt32{10, 99},
		ValidatorAddress:         validatorAddress,
		ValidatorSignerAddress:   validatorAddress,
		Timestamp:                StringInt64(time.Now().UnixNano()),
	}
	signature, err := privKey.Sign(buildPocProofsByNonceSignPayload(reqBody, modelARoot))
	assert.NoError(t, err)
	reqBody.Signature = base64.StdEncoding.EncodeToString(signature)

	body, err := json.Marshal(reqBody)
	assert.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/v1/poc/proofs/by-nonce", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e := echo.New()

	err = server.postPocProofsByNonce(e.NewContext(req, rec))
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp PocProofsResponse
	assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Len(t, resp.Proofs, 1)
	assert.Equal(t, int32(10), resp.Proofs[0].NonceValue)
	assert.Equal(t, uint32(0), resp.Proofs[0].LeafIndex)
	mockRecorder.AssertExpectations(t)
}

func postProofsForTest(t *testing.T, server *Server, reqBody *PocProofsRequest) int {
	t.Helper()
	body, err := json.Marshal(reqBody)
	assert.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v1/poc/proofs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	err = server.postPocProofs(echo.New().NewContext(req, rec))
	var httpErr *echo.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Code
	}
	assert.NoError(t, err)
	return rec.Code
}

func unsignedProofsRequest(validatorAddress string) *PocProofsRequest {
	return &PocProofsRequest{
		PocStageStartBlockHeight: 100,
		ModelId:                  "model-a",
		RootHash:                 base64.StdEncoding.EncodeToString(make([]byte, 32)),
		Count:                    1,
		LeafIndices:              []StringUint32{0},
		ValidatorAddress:         validatorAddress,
		ValidatorSignerAddress:   validatorAddress,
		Timestamp:                StringInt64(time.Now().UnixNano()),
		Signature:                base64.StdEncoding.EncodeToString(make([]byte, 64)),
	}
}

func TestPostPocProofs_UnknownValidatorCostsOneChainQuery(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	queryServer := &proofQueryServer{unknown: true}
	queryClient, cleanup := newProofQueryClient(t, queryServer)
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)

	server := &Server{
		artifactStore: store,
		recorder:      mockRecorder,
		authzCache:    authzcache.NewAuthzCache(mockRecorder),
	}

	unknown := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address()).String()
	for i := 0; i < 5; i++ {
		assert.Equal(t, http.StatusUnauthorized, postProofsForTest(t, server, unsignedProofsRequest(unknown)))
	}
	assert.Equal(t, int64(1), queryServer.accountCalls.Load())
	assert.Equal(t, int64(0), queryServer.granteesCalls.Load())
}

func TestPostPocProofs_MalformedRequestSkipsChain(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	queryServer := &proofQueryServer{unknown: true}
	queryClient, cleanup := newProofQueryClient(t, queryServer)
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)

	server := &Server{
		artifactStore: store,
		recorder:      mockRecorder,
		authzCache:    authzcache.NewAuthzCache(mockRecorder),
	}

	valid := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address()).String()

	badValidator := unsignedProofsRequest("not-an-address")
	badValidator.ValidatorSignerAddress = valid
	assert.Equal(t, http.StatusBadRequest, postProofsForTest(t, server, badValidator))

	badSigner := unsignedProofsRequest(valid)
	badSigner.ValidatorSignerAddress = strings.ToUpper(valid)
	assert.Equal(t, http.StatusBadRequest, postProofsForTest(t, server, badSigner))

	badSignature := unsignedProofsRequest(valid)
	badSignature.Signature = base64.StdEncoding.EncodeToString([]byte("short"))
	assert.Equal(t, http.StatusBadRequest, postProofsForTest(t, server, badSignature))

	assert.Equal(t, int64(0), queryServer.accountCalls.Load())
	assert.Equal(t, int64(0), queryServer.granteesCalls.Load())
}

func TestPostPocProofs_ChainLookupFailureIsRetryable(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	queryServer := &proofQueryServer{unavailable: true}
	queryClient, cleanup := newProofQueryClient(t, queryServer)
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)

	server := &Server{
		artifactStore: store,
		recorder:      mockRecorder,
		authzCache:    authzcache.NewAuthzCache(mockRecorder),
	}

	address := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address()).String()
	assert.Equal(t, http.StatusServiceUnavailable, postProofsForTest(t, server, unsignedProofsRequest(address)))
	assert.Equal(t, http.StatusServiceUnavailable, postProofsForTest(t, server, unsignedProofsRequest(address)))
	assert.Equal(t, int64(2), queryServer.accountCalls.Load())
}

func TestPostPocProofs_ForeignPrefixAddressSkipsChain(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	queryServer := &proofQueryServer{unknown: true}
	queryClient, cleanup := newProofQueryClient(t, queryServer)
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)

	server := &Server{
		artifactStore: store,
		recorder:      mockRecorder,
		authzCache:    authzcache.NewAuthzCache(mockRecorder),
	}

	foreign, err := sdk.Bech32ifyAddressBytes("other", secp256k1.GenPrivKey().PubKey().Address())
	assert.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, postProofsForTest(t, server, unsignedProofsRequest(foreign)))
	assert.Equal(t, int64(0), queryServer.accountCalls.Load())
}
