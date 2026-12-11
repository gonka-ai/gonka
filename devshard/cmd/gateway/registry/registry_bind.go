package registry

import (
	"devshard/transport"
	"devshard/user"
)

func (r *Registry) observeServedBindings(session EscrowSession, escrowID, model string) {
	served := session.UserSession()
	if r.servedBindings == nil || served == nil {
		return
	}
	observe := r.servedBindings
	served.SetServedBindingHandler(func(nonce uint64, _ int, participant string, verdict user.ServedBinding) {
		observe(escrowID, model, participant, nonce, verdict)
	})
}

func (r *Registry) bindPeerRPC(escrowID string, session EscrowSession) {
	if r.peerRPC == nil {
		return
	}
	dials := session.HostDials()
	peers := make([]string, 0, len(dials))
	for _, dial := range dials {
		if peer := transport.PeerChildID(dial.ParticipantKey, dial.RoutePrefix); peer != "" {
			peers = append(peers, peer)
		}
	}
	r.peerRPC.BindEscrowHosts(escrowID, peers)
}
