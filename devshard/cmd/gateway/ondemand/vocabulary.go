package ondemand

import (
	"errors"
	"time"

	"devshard/host"
)

const (
	answerSilent      = "silent"
	answerUnsupported = "unsupported"

	noHost = ""

	stepInterval       = 30 * time.Second
	stepTimeout        = 2 * time.Minute
	callTimeout        = 20 * time.Second
	saveTimeout        = 10 * time.Second
	executorWait       = 10 * time.Minute
	verdictWait        = 10 * time.Minute
	videoVerdictWait   = 32 * time.Minute
	concurrentEscrows  = 4
	validationsAtOnce  = 8
	silentCallsPerHost = 2
)

var (
	answerTaken          = host.OnDemandAnswerTaken.String()
	answerCannotValidate = host.OnDemandAnswerCannotValidate.String()
)

// Why a validation was not opened: no such answer, or no session here.
var (
	ErrUnknownAnswer = errors.New("no such answer")
	ErrUnknownEscrow = errors.New("escrow is not open here")
)
