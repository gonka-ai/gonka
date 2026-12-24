package registry

import (
	"context"
	"errors"
	"fmt"
	"io"

	"devshard/host"
	"devshard/user"
)

// ErrSendPanicked marks a send whose read of the host's reply panicked. See ../docs/race.md.
var ErrSendPanicked = errors.New("send panicked")

type replySender interface {
	SendOnly(ctx context.Context, prepared *user.PreparedInference, stream io.Writer, onReceipt func()) (*host.HostResponse, error)
}

// SendRecovering is SendOnly with a panic while the host's reply is read turned into ErrSendPanicked. See ../docs/race.md.
func SendRecovering(ctx context.Context, session replySender, prepared *user.PreparedInference, stream io.Writer, onReceipt func()) (reply *host.HostResponse, err error) {
	defer func() {
		if panicked := recover(); panicked != nil {
			reply, err = nil, fmt.Errorf("%w: %v", ErrSendPanicked, panicked)
		}
	}()
	return session.SendOnly(ctx, prepared, stream, onReceipt)
}

// SendAndApply sends the nonce and applies what the host answered to the escrow's state, also when the answer ended in an error.
func SendAndApply(ctx context.Context, session EscrowSession, prepared *user.PreparedInference, stream io.Writer, onReceipt func()) (*host.HostResponse, error) {
	userSession := session.UserSession()
	response, err := SendRecovering(ctx, userSession, prepared, stream, onReceipt)
	if response != nil {
		err = errors.Join(err, userSession.ProcessResponse(prepared.HostIdx(), response, prepared.Nonce()))
	}
	return response, err
}
