package public

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"decentralized-api/cosmosclient"
	"decentralized-api/internal/authzcache"
	"decentralized-api/poc/artifacts"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/labstack/echo/v4"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type proofQueryServer struct {
	types.UnimplementedQueryServer
	pubkeyB64 string
}

func (s *proofQueryServer) GranteesByMessageType(context.Context, *types.QueryGranteesByMessageTypeRequest) (*types.QueryGranteesByMessageTypeResponse, error) {
	return &types.QueryGranteesByMessageTypeResponse{}, nil
}

func (s *proofQueryServer) AccountByAddress(_ context.Context, req *types.QueryAccountByAddressRequest) (*types.QueryAccountByAddressResponse, error) {
	return &types.QueryAccountByAddressResponse{Pubkey: s.pubkeyB64}, nil
}

func newProofQueryClient(t *testing.T, server *proofQueryServer) (types.QueryClient, func()) {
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

func TestPocProofsRequest_SizeLimits(t *testing.T) {
	// Keep one more artifact than the limit so a rejection cannot come
	// from an out-of-range leaf or a missing nonce.
	const limit = int(types.MaxPocValidationSampleSize)
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()
	store.ActivateStage(100)
	model, err := store.GetOrCreateStore(100, "model-a")
	require.NoError(t, err)
	indices := make([]StringUint32, limit+1)
	nonces := make([]StringInt32, limit+1)
	for i := range indices {
		indices[i], nonces[i] = StringUint32(i), StringInt32(i+1)
		require.NoError(t, model.AddWithNode(int32(i+1), []byte{1, 2, 3, 4}, ""))
	}
	require.NoError(t, model.Flush())
	count, root := model.GetFlushedRoot()
	require.Equal(t, limit+1, int(count))

	key := secp256k1.GenPrivKey()
	q, cleanup := newProofQueryClient(t, &proofQueryServer{pubkeyB64: base64.StdEncoding.EncodeToString(key.PubKey().Bytes())})
	defer cleanup()
	recorder := &cosmosclient.MockCosmosMessageClient{}
	recorder.On("NewInferenceQueryClient").Return(q)
	recorder.On("GetSignerAddress").Return("participant-signer")
	recorder.On("SignBytes", mock.Anything).Return([]byte("response-signature"), nil)
	s := &Server{artifactStore: store, recorder: recorder, authzCache: authzcache.NewAuthzCache(recorder)}
	e := echo.New()
	e.POST("/v1/poc/proofs", s.postPocProofs)
	e.POST("/v1/poc/proofs/by-nonce", s.postPocProofsByNonce)
	sign := func(data []byte) string {
		sig, err := key.Sign(data)
		require.NoError(t, err)
		return base64.StdEncoding.EncodeToString(sig)
	}
	for _, size := range []int{0, limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			test := func(path, field string, payload any) {
				t.Helper()
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				w := httptest.NewRecorder()
				e.ServeHTTP(w, req)
				if size == limit {
					require.Equal(t, http.StatusOK, w.Code, field)
					var resp PocProofsResponse
					require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
					require.Len(t, resp.Proofs, limit)
					return
				}
				require.Equal(t, http.StatusBadRequest, w.Code, field)
				if size == 0 {
					require.Contains(t, w.Body.String(), field+" required")
				} else {
					require.Contains(t, w.Body.String(), fmt.Sprintf("too many %s (max %d)", field, limit))
				}
			}
			leaves := &PocProofsRequest{
				PocStageStartBlockHeight: 100, ModelId: "model-a", RootHash: base64.StdEncoding.EncodeToString(root),
				Count: StringUint32(count), LeafIndices: indices[:size], Timestamp: StringInt64(time.Now().UnixNano()),
				ValidatorAddress: "validator", ValidatorSignerAddress: "validator",
			}
			leaves.Signature = sign(buildPocProofsSignPayload(leaves, root))
			test("/v1/poc/proofs", "leaf_indices", leaves)
			byNonce := &PocProofsByNonceRequest{
				PocStageStartBlockHeight: 100, ModelId: "model-a", RootHash: leaves.RootHash,
				Count: StringUint32(count), Nonces: nonces[:size], Timestamp: leaves.Timestamp,
				ValidatorAddress: "validator", ValidatorSignerAddress: "validator",
			}
			byNonce.Signature = sign(buildPocProofsByNonceSignPayload(byNonce, root))
			test("/v1/poc/proofs/by-nonce", "nonces", byNonce)
		})
	}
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

func TestPostPocProofs_UsesModelScopedStore(t *testing.T) {
	store := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer store.Close()

	store.ActivateStage(100)

	modelAStore, err := store.GetOrCreateStore(100, "model-a")
	assert.NoError(t, err)
	assert.NoError(t, modelAStore.AddWithNode(1, []byte{1, 2, 3, 4}, ""))
	assert.NoError(t, modelAStore.Flush())
	modelACount, modelARoot := modelAStore.GetFlushedRoot()

	modelBStore, err := store.GetOrCreateStore(100, "model-b")
	assert.NoError(t, err)
	assert.NoError(t, modelBStore.AddWithNode(2, []byte{5, 6, 7, 8}, ""))
	assert.NoError(t, modelBStore.Flush())
	_, modelBRoot := modelBStore.GetFlushedRoot()
	assert.False(t, bytes.Equal(modelARoot, modelBRoot))

	privKey := secp256k1.GenPrivKey()
	pubKeyB64 := base64.StdEncoding.EncodeToString(privKey.PubKey().Bytes())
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
		ValidatorAddress:         "validator-address",
		ValidatorSignerAddress:   "validator-address",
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
	modelACount, modelARoot := modelAStore.GetFlushedRoot()

	modelBStore, err := store.GetOrCreateStore(100, "model-b")
	assert.NoError(t, err)
	assert.NoError(t, modelBStore.AddWithNode(10, []byte{9, 10, 11, 12}, ""))
	assert.NoError(t, modelBStore.Flush())
	_, modelBRoot := modelBStore.GetFlushedRoot()
	assert.False(t, bytes.Equal(modelARoot, modelBRoot))

	privKey := secp256k1.GenPrivKey()
	pubKeyB64 := base64.StdEncoding.EncodeToString(privKey.PubKey().Bytes())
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
		ValidatorAddress:         "validator-address",
		ValidatorSignerAddress:   "validator-address",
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
