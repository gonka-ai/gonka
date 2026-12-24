//go:build devshard_test

package transport

import "net/http"

// NewAttachedPeerForTest runs a single synchronous Attach over the supplied transport without starting Watch.
func NewAttachedPeerForTest(config PeerConnConfig, roundTripper http.RoundTripper) (*PeerConn, error) {
	peer := NewPeerConn(config)
	peer.http.Transport = roundTripper
	token, expires, err := peer.attach()
	if err != nil {
		peer.Close()
		return nil, err
	}
	peer.publishToken(token, expires)
	peer.setState(stateReady)
	return peer, nil
}
