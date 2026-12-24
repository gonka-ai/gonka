package testutil

import (
	"net/http"
	"net/http/httptest"
)

// HandlerRoundTripper runs unary requests against a handler in memory.
type HandlerRoundTripper struct {
	Handler http.Handler
}

// RoundTrip returns the response after the handler has finished writing it.
func (transport HandlerRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		defer request.Body.Close()
	}
	incoming := request.Clone(request.Context())
	incoming.RequestURI = request.URL.RequestURI()
	const testRemoteAddress = "127.0.0.1:12345"
	incoming.RemoteAddr = testRemoteAddress
	recorder := httptest.NewRecorder()
	transport.Handler.ServeHTTP(recorder, incoming)
	response := recorder.Result()
	response.Request = request
	return response, nil
}
