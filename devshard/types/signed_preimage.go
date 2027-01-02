package types

import (
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// See README.md, "Signature preimages".
const (
	DomainMsgValidation     = "devshard.validation.v1"
	DomainMsgValidationVote = "devshard.validationvote.v1"
	DomainTimeoutVote       = "devshard.timeoutvote.v1"
	DomainErrorMissVote     = "devshard.errormissvote.v1"
	DomainChatFrame         = "devshard.chatframe.v1"
	DomainChatFrameCombine  = "devshard.chatframe.combine.v1"
	DomainChatFrameEvent    = "devshard.chatframe.event.v1"
)

var signedPreimageDomain = map[protoreflect.FullName]string{
	"devshard.v1.MsgValidation":             DomainMsgValidation,
	"devshard.v1.MsgValidationVote":         DomainMsgValidationVote,
	"devshard.v1.TimeoutVoteContent":        DomainTimeoutVote,
	"devshard.v1.ErrorMissVoteContent":      DomainErrorMissVote,
	"devshard.v1.ChatFrameSignatureContent": DomainChatFrame,
}

func SignedPreimageDomain(msg proto.Message) string {
	if msg == nil {
		return ""
	}
	return signedPreimageDomain[msg.ProtoReflect().Descriptor().FullName()]
}

func CanonicalSignedBytes(msg proto.Message) ([]byte, error) {
	if msg == nil {
		return nil, fmt.Errorf("nil signed proto")
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return nil, err
	}
	domain := SignedPreimageDomain(msg)
	if domain == "" {
		return body, nil
	}
	out := make([]byte, 0, len(domain)+len(body))
	out = append(out, domain...)
	out = append(out, body...)
	return out, nil
}
