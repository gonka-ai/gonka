package admin

import (
	"decentralized-api/apiconfig"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
)

func TestLaterDuplicateBatchIndex(t *testing.T) {
	nodes := []apiconfig.InferenceNodeConfig{
		{Id: "a"},
		{Id: "b"},
		{Id: "a"},
		{Id: "b"},
		{Id: "c"},
	}

	_, dup := laterDuplicateBatchIndex(nodes, 0)
	require.False(t, dup)
	_, dup = laterDuplicateBatchIndex(nodes, 1)
	require.False(t, dup)

	first, dup := laterDuplicateBatchIndex(nodes, 2)
	require.True(t, dup)
	require.Equal(t, 0, first)

	first, dup = laterDuplicateBatchIndex(nodes, 3)
	require.True(t, dup)
	require.Equal(t, 1, first)

	_, dup = laterDuplicateBatchIndex(nodes, 4)
	require.False(t, dup)
}

func TestNodeIDParam(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{"plain id", "/admin/v1/nodes/node-1", "node-1"},
		{"escaped slash", "/admin/v1/nodes/rack%2Fgpu-0", "rack/gpu-0"},
		{"escaped slash and space", "/admin/v1/nodes/rack%2Fgpu%200", "rack/gpu 0"},
		{"escaped space only", "/admin/v1/nodes/gpu%200", "gpu 0"},
		{"escaped hash", "/admin/v1/nodes/gpu%230", "gpu#0"},
		{"literal percent", "/admin/v1/nodes/gpu%2541", "gpu%41"},
		{"dot", "/admin/v1/nodes/gpu.0", "gpu.0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()
			var got string
			var gotErr error
			handler := func(c echo.Context) error {
				got, gotErr = nodeIDParam(c)
				return c.NoContent(http.StatusOK)
			}
			e.POST("/admin/v1/nodes/:id/disable", handler)
			e.DELETE("/admin/v1/nodes/:id", handler)

			for _, req := range []*http.Request{
				httptest.NewRequest(http.MethodPost, tc.path+"/disable", nil),
				httptest.NewRequest(http.MethodDelete, tc.path, nil),
			} {
				got, gotErr = "", nil
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, "route did not match %s %s", req.Method, req.URL.String())
				require.NoError(t, gotErr)
				require.Equal(t, tc.want, got)
			}
		})
	}
}
